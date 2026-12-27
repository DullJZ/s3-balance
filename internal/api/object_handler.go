package api

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gorilla/mux"
)

// handleObjectOperations 处理对象相关操作
func (h *S3Handler) handleObjectOperations(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	key := vars["key"]

	// 记录操作指标
	start := time.Now()
	method := r.Method
	var status = "success"
	defer func() {
		if h.metrics != nil {
			duration := time.Since(start).Seconds()
			h.metrics.RecordS3Operation(method, bucketName, status)
			h.metrics.RecordS3OperationDuration(method, bucketName, duration)
		}
	}()

	switch r.Method {
	case "GET":
		h.handleGetObject(w, r, bucketName, key)
	case "HEAD":
		h.handleHeadObject(w, r, bucketName, key)
	case "PUT":
		h.handlePutObject(w, r, bucketName, key)
	case "DELETE":
		h.handleDeleteObject(w, r, bucketName, key)
	}
}

// handleGetObject 获取对象（默认使用预签名URL重定向）
func (h *S3Handler) handleGetObject(w http.ResponseWriter, r *http.Request, bucketName string, key string) {
	requestedBucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok || !requestedBucket.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}

	mapping, err := h.storage.GetVirtualBucketMapping(bucketName, key)
	if err != nil {
		h.sendS3Error(w, "NoSuchKey", "The specified key does not exist", key)
		return
	}
	if h.serveReplicaRead(w, r, mapping) {
		return
	}
	targetBucket, ok := h.bucketManager.GetBucket(mapping.RealBucketName)
	if !ok || targetBucket.IsVirtual() || targetBucket.Client == nil {
		h.sendS3Error(w, "InternalError", "Backend client unavailable", key)
		return
	}
	realKey := mapping.RealObjectKey

	h.recordBackendOperation(targetBucket, bucket.OperationTypeB)
	downloadInfo, err := h.presigner.GenerateDownloadURL(r.Context(), targetBucket, realKey)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to generate download URL", key)
		return
	}

	// A redirect cannot guarantee that the client resends range and conditional headers.
	proxy := h.proxyModeEnabled()
	for _, header := range getTransferHeaders {
		proxy = proxy || len(r.Header.Values(header)) != 0
	}
	if !proxy {
		http.Redirect(w, r, downloadInfo.URL, http.StatusFound)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), downloadInfo.Method, downloadInfo.URL, nil)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to create download request", key)
		return
	}
	for _, header := range getTransferHeaders {
		for _, value := range r.Header.Values(header) {
			req.Header.Add(header, value)
		}
	}
	// Prevent Go's transparent gzip decompression from changing the representation.
	req.Header.Set("Accept-Encoding", "identity")
	if values := r.Header.Values("Accept-Encoding"); len(values) != 0 {
		req.Header["Accept-Encoding"] = values
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to fetch object", key)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && r.Header.Get("Range") != "" && r.Header.Get("If-Range") == "" {
		h.sendXMLResponse(w, http.StatusBadGateway, ErrorResponse{
			Code: "InternalError", Message: "Backend ignored the requested range", Resource: key,
		})
		return
	}
	copyTransferResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		log.Printf("Error streaming response body for key %s: %v", key, err)
	}
}

// handleHeadObject 获取对象元数据
func (h *S3Handler) handleHeadObject(w http.ResponseWriter, r *http.Request, bucketName string, key string) {
	requestedBucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok || !requestedBucket.IsVirtual() {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	mapping, err := h.storage.GetVirtualBucketMapping(bucketName, key)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if h.serveReplicaRead(w, r, mapping) {
		return
	}
	targetBucket, ok := h.bucketManager.GetBucket(mapping.RealBucketName)
	if !ok || targetBucket.IsVirtual() {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	realKey := mapping.RealObjectKey
	obj, err := h.storage.GetObjectInfoInBucket(realKey, targetBucket.Config.Name)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	h.setObjectHeaders(w, obj)
	etag := obj.ETag
	if etag == "" && targetBucket.Client != nil {
		// Fetch the real ETag for legacy rows without rewriting their metadata.
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		h.recordBackendOperation(targetBucket, bucket.OperationTypeB)
		out, err := targetBucket.Client.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(targetBucket.Config.Name),
			Key:    aws.String(realKey),
		})
		if err == nil {
			etag = aws.ToString(out.ETag)
		}
	}
	if etag == "" {
		w.Header().Del("ETag")
	} else {
		w.Header().Set("ETag", etag)
	}
	for key, value := range obj.Metadata {
		if text, ok := value.(string); ok {
			// Use the lowercase wire suffix as the client metadata key.
			w.Header()["x-amz-meta-"+strings.ToLower(key)] = []string{text}
		}
	}
	w.WriteHeader(http.StatusOK)
}

// handlePutObject 上传对象
func (h *S3Handler) handlePutObject(w http.ResponseWriter, r *http.Request, bucketName string, key string) {
	// Validate and spool streaming uploads before quota, mapping or backend work.
	payload, failure := h.prepareUploadPayload(r)
	if failure != nil {
		h.sendS3Error(w, failure.code, failure.message, key)
		return
	}
	defer payload.cleanup()
	contentLength := payload.length

	if copySource := r.Header.Get("x-amz-copy-source"); copySource != "" {
		h.handleCopyObject(w, r, bucketName, key, copySource)
		return
	}

	requestedBucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok || !requestedBucket.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}

	if requestedBucket.Config.Replication != nil {
		h.putReplicated(w, r, bucketName, key, payload, r.Header, false)
		return
	}
	if strings.HasPrefix(key, storage.ReplicaPrefix) {
		h.sendS3Error(w, "InvalidArgument", "Reserved physical object prefix", key)
		return
	}
	defer h.lockLegacyObject(key)()
	var targetBucket *bucket.BucketInfo
	realKey := key
	newMapping := false
	mapping, err := h.storage.GetVirtualBucketMapping(bucketName, key)
	if err != nil {
		targetBucket, err = h.balancer.SelectBucket(key, contentLength)
		if err != nil {
			h.sendS3Error(w, "InsufficientStorage", "No bucket has enough space", key)
			return
		}
		newMapping = true
	} else {
		targetBucket, ok = h.bucketManager.GetBucket(mapping.RealBucketName)
		if !ok {
			h.sendS3Error(w, "InternalError", "Mapped real bucket not found", key)
			return
		}
		realKey = mapping.RealObjectKey
		if realKey != key {
			// A zero-copy alias must not overwrite the source object's payload.
			h.sendS3Error(w, "InvalidRequest", "Cannot overwrite a zero-copy alias", key)
			return
		}
	}
	var oldSize int64
	if prev, err := h.storage.GetObjectInfoInBucket(realKey, targetBucket.Config.Name); err == nil {
		oldSize = prev.Size
	}
	if contentLength > oldSize && contentLength-oldSize > targetBucket.GetAvailableSpace() {
		h.sendS3Error(w, "InsufficientStorage", "Bucket does not have enough space", key)
		return
	}
	h.recordBackendOperation(targetBucket, bucket.OperationTypeA)

	contentType := r.Header.Get("Content-Type")
	metadata := transferMetadata(r.Header)
	uploadInfo, err := h.presigner.GenerateUploadURL(r.Context(), targetBucket, realKey, contentType, metadata)
	if err != nil {
		log.Printf("Failed to generate upload URL for key %s in bucket %s: %v", key, targetBucket.Config.Name, err)
		h.sendS3Error(w, "InternalError", "Failed to generate upload URL", key)
		return
	}

	signed := make(http.Header, len(uploadInfo.Headers))
	for k, v := range uploadInfo.Headers {
		signed.Set(k, v)
	}
	req, err := payload.backendRequest(r.Context(), uploadInfo.Method, uploadInfo.URL, r.Header, signed)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to create upload request", key)
		return
	}

	// 执行上传
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		h.sendS3Error(w, "InternalError", "Failed to upload object", key)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		etag := resp.Header.Get("ETag")
		if err := h.storage.RecordObjectWithETag(realKey, targetBucket.Config.Name, contentLength, metadata, etag, contentType); err != nil {
			log.Printf("Failed to record uploaded object %s: %v", realKey, err)
			h.sendS3Error(w, "InternalError", "Failed to record uploaded object", key)
			return
		}
		targetBucket.UpdateUsedSize(contentLength - oldSize)
		if newMapping {
			if err := h.storage.CreateVirtualBucketMapping(bucketName, key, targetBucket.Config.Name, realKey); err != nil {
				h.sendS3Error(w, "InternalError", "Failed to create virtual bucket file mapping", key)
				return
			}
		}

		copyUploadResultHeaders(w.Header(), resp.Header, payload)
		w.WriteHeader(http.StatusOK)
	} else {
		// Bound error logging independently of the object size.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		log.Printf("Upload failed with status %d: %s", resp.StatusCode, string(body))
		h.sendS3Error(w, "InternalError", fmt.Sprintf("Upload failed with status %d", resp.StatusCode), key)
	}
}

// handleCopyObject materializes copies for replicated destinations.
func (h *S3Handler) handleCopyObject(w http.ResponseWriter, r *http.Request, destBucket, destKey, copySource string) {
	// 解析复制源 (格式: /source-bucket/source-key 或 source-bucket/source-key)
	copySource = strings.TrimPrefix(copySource, "/")
	parts := strings.SplitN(copySource, "/", 2)
	if len(parts) != 2 {
		h.sendS3Error(w, "InvalidArgument", "Invalid copy source format", copySource)
		return
	}

	sourceBucket := parts[0]
	sourceKey := parts[1]

	// URL 解码源对象键
	sourceKey, err := url.PathUnescape(sourceKey)
	if err != nil {
		h.sendS3Error(w, "InvalidArgument", "Invalid source key encoding", sourceKey)
		return
	}

	// 检查目标存储桶是否存在
	_, ok := h.bucketManager.GetBucket(destBucket)
	if !ok {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", destBucket)
		return
	}

	// 检查源存储桶是否存在
	_, ok = h.bucketManager.GetBucket(sourceBucket)
	if !ok {
		h.sendS3Error(w, "NoSuchBucket", "The source bucket does not exist", sourceBucket)
		return
	}

	// 获取源对象的映射信息
	sourceMapping, err := h.storage.GetVirtualBucketMapping(sourceBucket, sourceKey)
	if err != nil {
		log.Printf("Failed to get source object mapping %s: %v", sourceKey, err)
		h.sendS3Error(w, "NoSuchKey", "The specified key does not exist", sourceKey)
		return
	}

	// 复制操作只创建新的虚拟映射，指向相同的真实对象（零拷贝）
	destBucketInfo, destOk := h.bucketManager.GetBucket(destBucket)
	if !destOk || !destBucketInfo.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The destination bucket does not exist", destBucket)
		return
	}

	if destBucketInfo.Config.Replication != nil {
		h.copyReplicated(w, r, sourceMapping, destBucket, destKey)
		return
	}
	if strings.HasPrefix(destKey, storage.ReplicaPrefix) {
		h.sendS3Error(w, "InvalidArgument", "Reserved physical object prefix", destKey)
		return
	}
	// An alias must not attach to an obsolete replica generation.
	h.replication.publish.Lock()
	defer h.replication.publish.Unlock()
	current, err := h.storage.GetVirtualBucketMapping(sourceBucket, sourceKey)
	if err != nil || current.RealObjectKey != sourceMapping.RealObjectKey || current.RealBucketName != sourceMapping.RealBucketName {
		h.sendS3Error(w, "NoSuchKey", "Copy source changed", sourceKey)
		return
	}
	existing, _ := h.storage.GetVirtualBucketMapping(destBucket, destKey)
	if existing != nil && (strings.HasPrefix(existing.RealObjectKey, storage.ReplicaPrefix) || strings.HasPrefix(sourceMapping.RealObjectKey, storage.ReplicaPrefix)) {
		h.sendS3Error(w, "InvalidRequest", "Cannot replace a replica mapping with a single-target alias", destKey)
		return
	}
	// 创建新的虚拟存储桶映射，指向相同的真实bucket和真实key
	if err := h.storage.CreateVirtualBucketMapping(destBucket, destKey, sourceMapping.RealBucketName, sourceMapping.RealObjectKey); err != nil {
		log.Printf("Failed to create virtual bucket mapping for copied object %s: %v", destKey, err)
		h.sendS3Error(w, "InternalError", "Failed to create virtual bucket file mapping", destKey)
		return
	}

	// 获取源对象信息用于响应
	sourceObj, err := h.storage.GetObjectInfoInBucket(sourceMapping.RealObjectKey, sourceMapping.RealBucketName)
	if err != nil {
		log.Printf("Failed to get source object info: %v", err)
	}

	result := struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag,omitempty"`
	}{LastModified: time.Now().UTC().Format(time.RFC3339)}
	if sourceObj != nil {
		result.LastModified = sourceObj.UpdatedAt.UTC().Format(time.RFC3339)
		result.ETag = sourceObj.ETag
	}
	h.sendXMLResponse(w, http.StatusOK, result)

	log.Printf("Object copied successfully: %s -> %s", sourceKey, destKey)
}

// handleDeleteObject 删除对象
func (h *S3Handler) handleDeleteObject(w http.ResponseWriter, r *http.Request, bucketName string, key string) {
	requestedBucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}
	if requestedBucket.IsVirtual() {
		if err := h.deleteMappedKey(r.Context(), bucketName, key); err != nil {
			log.Printf("Failed to delete %s/%s: %v", bucketName, key, err)
			h.sendS3Error(w, "InternalError", "Failed to delete object", key)
			return
		}
		h.tryReplicaCleanup()
	}
	w.WriteHeader(http.StatusNoContent)
}
