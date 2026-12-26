package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const (
	unsignedTrailerPayload = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	maxStreamedUpload      = 5 << 30
)

var nvmeTable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// A streaming upload is fully validated before publishing its seekable, decoded
// body. Ordinary uploads retain the original reader and do not touch disk.
type uploadPayload struct {
	body            io.ReadCloser
	length          int64
	contentEncoding string
	checksumName    string
	checksumValue   string
	cleanup         func()
}

type uploadPayloadError struct{ code, message string }

func prepareUploadPayload(r *http.Request) (uploadPayload, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	payload := uploadPayload{body: r.Body, length: r.ContentLength, contentEncoding: r.Header.Get("Content-Encoding"), cleanup: func() {}}
	var encodings []string
	awsChunked := 0
	for _, header := range r.Header.Values("Content-Encoding") {
		for _, value := range strings.Split(header, ",") {
			value = strings.TrimSpace(value)
			if strings.EqualFold(value, "aws-chunked") {
				awsChunked++
			} else if value != "" {
				encodings = append(encodings, value)
			}
		}
	}
	modes := r.Header.Values("X-Amz-Content-Sha256")
	streaming := false
	for _, mode := range modes {
		streaming = streaming || strings.Contains(strings.ToUpper(mode), "STREAMING-")
	}
	trailers := r.Header.Values("X-Amz-Trailer")
	decodedLengths := r.Header.Values("X-Amz-Decoded-Content-Length")
	if !streaming && awsChunked == 0 && len(trailers) == 0 && len(decodedLengths) == 0 {
		if payload.length < 0 {
			return uploadPayload{}, &uploadPayloadError{"MissingContentLength", "Content-Length header is required"}
		}
		return payload, nil
	}
	if len(modes) != 1 || modes[0] != unsignedTrailerPayload || awsChunked != 1 || len(trailers) != 1 || len(decodedLengths) != 1 || len(r.Trailer) != 0 {
		return uploadPayload{}, invalid
	}
	length, err := strconv.ParseUint(decodedLengths[0], 10, 64)
	if err != nil {
		return uploadPayload{}, invalid
	}
	if length > maxStreamedUpload {
		return uploadPayload{}, &uploadPayloadError{"EntityTooLarge", "Decoded upload exceeds the 5 GiB limit"}
	}
	name := strings.ToLower(strings.TrimSpace(trailers[0]))
	checksum := trailerChecksum(name)
	if checksum == nil || r.Body == nil {
		return uploadPayload{}, invalid
	}
	if algorithms := r.Header.Values("X-Amz-Sdk-Checksum-Algorithm"); len(algorithms) != 0 {
		if len(algorithms) != 1 || !strings.EqualFold("x-amz-checksum-"+algorithms[0], name) {
			return uploadPayload{}, invalid
		}
	}
	for header := range r.Header {
		if lower := strings.ToLower(header); strings.HasPrefix(lower, "x-amz-checksum-") && lower != "x-amz-checksum-type" {
			return uploadPayload{}, invalid
		}
	}
	file, err := os.CreateTemp("", "s3-balance-upload-*")
	if err != nil {
		return uploadPayload{}, &uploadPayloadError{"InternalError", "Failed to create upload spool"}
	}
	cleanup := func() {
		file.Close()
		os.Remove(file.Name())
	}
	value, failure := decodeUploadStream(r.Context(), r.Body, file, int64(length), name, checksum)
	if failure != nil {
		cleanup()
		return uploadPayload{}, failure
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return uploadPayload{}, &uploadPayloadError{"InternalError", "Failed to rewind upload spool"}
	}
	return uploadPayload{file, int64(length), strings.Join(encodings, ", "), name, value, cleanup}, nil
}

func trailerChecksum(name string) hash.Hash {
	switch name {
	case "x-amz-checksum-crc32":
		return crc32.NewIEEE()
	case "x-amz-checksum-crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "x-amz-checksum-crc64nvme":
		return crc64.New(nvmeTable)
	case "x-amz-checksum-sha1":
		return sha1.New()
	case "x-amz-checksum-sha256":
		return sha256.New()
	default:
		return nil
	}
}

func readUploadLine(r *bufio.Reader) (string, bool) {
	line, err := r.ReadSlice('\n')
	if err != nil || len(line) < 2 || line[len(line)-2] != '\r' {
		return "", false
	}
	return string(line[:len(line)-2]), true
}

func decodeUploadStream(ctx context.Context, body io.Reader, dst io.Writer, length int64, name string, checksum hash.Hash) (string, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	lengthMismatch := &uploadPayloadError{"InvalidRequest", "Decoded payload does not match x-amz-decoded-content-length"}
	r := bufio.NewReaderSize(body, 256)
	buffer := make([]byte, 32<<10)
	remaining := uint64(length)
	for {
		if ctx.Err() != nil {
			return "", invalid
		}
		line, ok := readUploadLine(r)
		if !ok || len(line) == 0 || len(line) > 16 || strings.Trim(line, "0123456789abcdefABCDEF") != "" {
			return "", invalid
		}
		size, err := strconv.ParseUint(line, 16, 64)
		if err != nil {
			return "", invalid
		}
		if size > remaining {
			return "", lengthMismatch
		}
		if size == 0 {
			break
		}
		remaining -= size
		for size > 0 {
			if ctx.Err() != nil {
				return "", invalid
			}
			n := min(size, uint64(len(buffer)))
			chunk := buffer[:n]
			if _, err := io.ReadFull(r, chunk); err != nil {
				return "", invalid
			}
			if written, err := dst.Write(chunk); err != nil || written != len(chunk) {
				return "", &uploadPayloadError{"InternalError", "Failed to write upload spool"}
			}
			checksum.Write(chunk)
			size -= n
		}
		if line, ok := readUploadLine(r); !ok || line != "" {
			return "", invalid
		}
	}
	if remaining != 0 {
		return "", lengthMismatch
	}
	trailer, ok := readUploadLine(r)
	key, value, found := strings.Cut(trailer, ":")
	if !ok || !found || !strings.EqualFold(name, key) {
		return "", invalid
	}
	value = strings.Trim(value, " \t")
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != checksum.Size() || base64.StdEncoding.EncodeToString(decoded) != value {
		return "", invalid
	}
	if end, ok := readUploadLine(r); !ok || end != "" {
		return "", invalid
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return "", invalid
	}
	if !bytes.Equal(decoded, checksum.Sum(nil)) {
		return "", &uploadPayloadError{"BadDigest", "The checksum did not match the decoded upload"}
	}
	return value, nil
}

func (p uploadPayload) backendRequest(ctx context.Context, method, url string, incoming http.Header, signed http.Header) (*http.Request, error) {
	body := p.body
	if p.length == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = p.length
	if contentType := incoming.Get("Content-Type"); contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if p.contentEncoding != "" {
		req.Header.Set("Content-Encoding", p.contentEncoding)
	}
	applyPresignedHeaders(req, signed)
	return req, nil
}

func applyPresignedHeaders(req *http.Request, signed http.Header) {
	for key, values := range signed {
		if strings.EqualFold(key, "Host") {
			if len(values) > 0 {
				req.Host = values[0]
			}
			continue
		}
		req.Header[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
}

func transferMetadata(headers http.Header) map[string]string {
	metadata := make(map[string]string)
	for key, values := range headers {
		if name, ok := strings.CutPrefix(strings.ToLower(key), "x-amz-meta-"); ok && name != "" && len(values) != 0 {
			metadata[name] = strings.Join(values, ",")
		}
	}
	return metadata
}

var getTransferHeaders = []string{"Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"}

// These are end-to-end response headers; never forward transport headers or
// synthesize a whole-object Content-Length for partial/error responses.
func copyTransferResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-amz-meta-") {
			// SDKs can use the wire suffix as the metadata map key.
			dst[lower] = append([]string(nil), values...)
			continue
		}
		switch lower {
		case "accept-ranges", "cache-control", "content-disposition", "content-encoding", "content-language", "content-length", "content-range", "content-type", "etag", "expires", "last-modified":
		default:
			if !strings.HasPrefix(lower, "x-amz-checksum-") {
				continue
			}
		}
		dst[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
}

func copyUploadResultHeaders(dst, src http.Header, payload uploadPayload) {
	for key, values := range src {
		if strings.EqualFold(key, "ETag") || strings.HasPrefix(strings.ToLower(key), "x-amz-checksum-") {
			dst[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
		}
	}
	if payload.checksumName != "" && dst.Get(payload.checksumName) == "" {
		dst.Set(payload.checksumName, payload.checksumValue)
	}
}
