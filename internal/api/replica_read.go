package api

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Bound the wait for each candidate without imposing a deadline on the body.
// A slow or unreachable primary must leave time for the next source.
var replicaReadClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 5 * time.Second
	transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 5 * time.Second
	return &http.Client{Transport: transport}
}()

func (h *S3Handler) readReplicas(mapping *storage.VirtualBucketMapping) ([]storage.Replica, error) {
	if !strings.HasPrefix(mapping.RealObjectKey, storage.ReplicaPrefix) {
		return nil, nil
	}
	return h.storage.ReadyReplicas(mapping.RealBucketName, mapping.RealObjectKey)
}

func (h *S3Handler) serveReplicaRead(w http.ResponseWriter, r *http.Request, mapping *storage.VirtualBucketMapping) bool {
	copies, err := h.readReplicas(mapping)
	if err == nil && len(copies) == 0 {
		return false
	}
	var resp *http.Response
	if err == nil {
		resp, err = h.fetchReplica(r.Context(), r.Method, r.Header, copies)
	}
	if err != nil {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusBadGateway)
		} else {
			h.sendXMLResponse(w, http.StatusBadGateway, ErrorResponse{Code: "InternalError", Message: "Failed to fetch object", Resource: mapping.ObjectKey})
		}
		return true
	}
	defer resp.Body.Close()
	copyTransferResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, resp.Body); err != nil {
			log.Printf("Error streaming replica for key %s: %v", mapping.ObjectKey, err)
		}
	}
	return true
}

// The caller owns the stream. COPY must never accept a partial response or an
// error document as the new object's contents.
func (h *S3Handler) openReplicaCopy(ctx context.Context, mapping *storage.VirtualBucketMapping) (io.ReadCloser, int64, http.Header, error) {
	copies, err := h.readReplicas(mapping)
	if err != nil {
		return nil, 0, nil, err
	}
	legacy := len(copies) == 0
	if legacy {
		copies = []storage.Replica{{Bucket: mapping.RealBucketName, Key: mapping.RealObjectKey}}
	}
	resp, err := h.fetchReplica(ctx, http.MethodGet, nil, copies)
	if err != nil {
		return nil, 0, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, 0, nil, fmt.Errorf("copy source returned %s", resp.Status)
	}
	size := resp.ContentLength
	if size < 0 {
		size = copies[0].Size
		if legacy { // Legacy source with chunked transfer encoding.
			obj, err := h.storage.GetObjectInfoInBucket(mapping.RealObjectKey, mapping.RealBucketName)
			if err != nil {
				resp.Body.Close()
				return nil, 0, nil, err
			}
			size = obj.Size
		}
	}
	return resp.Body, size, resp.Header, nil
}

// Only retry before handing the response to the caller. A mid-stream failure
// must not append a second representation to a partially written response.
func (h *S3Handler) fetchReplica(ctx context.Context, method string, incoming http.Header, copies []storage.Replica) (*http.Response, error) {
	logical := copies[0].ETag
	for i, replica := range copies {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target, ok := h.bucketManager.GetBucket(replica.Bucket)
		if !ok || target.IsVirtual() || target.Client == nil || !target.IsAvailable() {
			continue
		}
		req, err := h.replicaRequest(ctx, method, target, replica.Key)
		if err != nil {
			continue
		}
		setReplicaReadHeaders(req.Header, incoming, logical, replica.ETag)
		h.recordBackendOperation(target, bucket.OperationTypeB)
		resp, err := replicaReadClient.Do(req)
		if err != nil {
			continue
		}
		status := resp.StatusCode
		if i+1 < len(copies) && (status == http.StatusNotFound || status == http.StatusTooManyRequests || status >= 500) {
			resp.Body.Close()
			continue
		}
		if status == http.StatusOK && req.Header.Get("Range") != "" && req.Header.Get("If-Range") == "" {
			resp.Body.Close()
			continue
		}
		if logical != "" && (status < 400 || status == http.StatusPreconditionFailed || status == http.StatusRequestedRangeNotSatisfiable) {
			resp.Header.Set("ETag", logical)
		}
		return resp, nil
	}
	return nil, fmt.Errorf("no readable copy available")
}

func (h *S3Handler) replicaRequest(ctx context.Context, method string, target *bucket.BucketInfo, key string) (*http.Request, error) {
	if method == http.MethodHead {
		signed, err := s3.NewPresignClient(target.Client).PresignHeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(target.Config.Name), Key: aws.String(key),
		})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, signed.URL, nil)
		if err != nil {
			return nil, err
		}
		applyPresignedHeaders(req, signed.SignedHeader)
		return req, nil
	}
	download, err := h.presigner.GenerateDownloadURL(ctx, target, key)
	if err != nil {
		return nil, err
	}
	return http.NewRequestWithContext(ctx, method, download.URL, nil)
}

// A comma can be part of a quoted entity-tag. Swap complete tags in both
// directions so a client presenting only the backup's tag cannot match it.
var replicaEntityTag = regexp.MustCompile(`"[^"]*"`)

func setReplicaReadHeaders(dst, src http.Header, logical, physical string) {
	dst.Set("Accept-Encoding", "identity")
	if values := src.Values("Accept-Encoding"); len(values) > 0 {
		dst["Accept-Encoding"] = values
	}
	for _, key := range getTransferHeaders {
		for _, value := range src.Values(key) {
			if (key == "If-Match" || key == "If-None-Match") && logical != "" && physical != "" && logical != physical {
				value = replicaEntityTag.ReplaceAllStringFunc(value, func(tag string) string {
					switch tag {
					case logical:
						return physical
					case physical:
						return logical
					}
					return tag
				})
			}
			dst.Add(key, value)
		}
	}
	// S3 need not implement If-Range. Resolve strong tag comparisons here;
	// leave HTTP-date validators to the backend with the other date conditions.
	if value := dst.Get("If-Range"); logical != "" && strings.Contains(value, `"`) {
		if value != logical || strings.HasPrefix(value, "W/") {
			dst.Del("Range")
		}
		dst.Del("If-Range")
	}
}
