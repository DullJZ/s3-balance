package api

import (
	"net/http"
	"time"

	"github.com/gorilla/mux"
)

// handleListBuckets 处理列出所有存储桶请求
func (h *S3Handler) handleListBuckets(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() {
		if h.storage == nil {
			return
		}
		h.recordAccessLog(r, "list_buckets", "", "", 0, true, "", time.Since(start))
	}()

	buckets := h.bucketManager.GetAllBuckets()

	result := ListBucketsResult{
		Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/",
		Owner: Owner{
			ID:          "s3-balance",
			DisplayName: "S3 Balance Service",
		},
		Buckets: Buckets{
			Bucket: make([]BucketInfo, 0, len(buckets)),
		},
	}

	for _, b := range buckets {
		// 只显示启用的虚拟存储桶，对客户端隐藏底层真实存储桶
		if b.IsAvailable() && b.Config.Enabled && b.Config.Virtual {
			result.Buckets.Bucket = append(result.Buckets.Bucket, BucketInfo{
				Name:         b.Config.Name,
				CreationDate: time.Now().Add(-24 * time.Hour), // 模拟创建时间
			})
		}
	}

	h.sendXMLResponse(w, http.StatusOK, result)
}

// handleBucketOperations 处理存储桶相关操作
func (h *S3Handler) handleBucketOperations(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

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
		if r.URL.Query().Has("location") {
			h.handleGetBucketLocation(w, bucketName)
			return
		}
		h.handleListObjects(w, r, bucketName)
	case "HEAD":
		h.handleHeadBucket(w, r, bucketName)
	case "PUT":
		h.handleCreateBucket(w, r, bucketName)
	case "DELETE":
		h.handleDeleteBucket(w, r, bucketName)
	}
}

func (h *S3Handler) handleGetBucketLocation(w http.ResponseWriter, bucketName string) {
	bucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok || !bucket.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}
	// Virtual buckets can span physical regions; the standard empty location
	// value represents the service's default (us-east-1), not a backend region.
	h.sendXMLResponse(w, http.StatusOK, LocationConstraint{Xmlns: s3Namespace})
}

// handleListObjects 列出存储桶中的对象
func (h *S3Handler) handleListObjects(w http.ResponseWriter, r *http.Request, bucketName string) {
	// 检查bucket是否存在
	bucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
		return
	}

	// 如果是虚拟存储桶，列出虚拟存储桶中的对象
	if bucket.IsVirtual() {
		switch r.URL.Query().Get("list-type") {
		case "":
			h.handleListObjectsForVirtualBucket(w, r, bucketName)
		case "2":
			h.handleListObjectsV2(w, r, bucketName)
		default:
			h.sendS3Error(w, "InvalidArgument", "Unsupported list-type", bucketName)
		}
		return
	}

	// 如果不是虚拟存储桶，拒绝客户端访问真实存储桶
	h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", bucketName)
}

// handleListObjectsForVirtualBucket 列出虚拟存储桶中的对象
func (h *S3Handler) handleListObjectsForVirtualBucket(w http.ResponseWriter, r *http.Request, bucketName string) {
	q := r.URL.Query()
	res := ListBucketResult{
		Xmlns: s3Namespace, Name: bucketName, Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"),
		Marker: q.Get("marker"), EncodingType: q.Get("encoding-type"),
	}
	maxKeys, err := listingMaxKeys(q)
	if err != nil {
		h.sendS3Error(w, "InvalidArgument", "Invalid max-keys", bucketName)
		return
	}
	res.MaxKeys = maxKeys
	if q.Has("encoding-type") && res.EncodingType != "url" {
		h.sendS3Error(w, "InvalidArgument", "Unsupported encoding-type", bucketName)
		return
	}
	if res.MaxKeys > 0 {
		objects, err := h.storage.ListMappedObjects(bucketName)
		if err != nil {
			h.sendS3Error(w, "InternalError", "Failed to list virtual bucket objects", bucketName)
			return
		}
		cursor := listingCursor{Bucket: bucketName, Prefix: res.Prefix, Delimiter: res.Delimiter, After: res.Marker}
		page := buildListingPage(cursor, objects, res.MaxKeys, &Owner{})
		res.Contents, res.CommonPrefixes = page.contents, page.commonPrefixes
		res.IsTruncated = page.nextAfter != ""
		// Without a delimiter, clients use the last key as the next marker.
		if res.Delimiter != "" {
			res.NextMarker = page.nextAfter
		}
	}
	if res.EncodingType == "url" {
		encodeListingFields(res.Contents, res.CommonPrefixes, &res.Prefix, &res.Delimiter, &res.Marker, &res.NextMarker)
	}
	h.sendXMLResponse(w, http.StatusOK, res)
}

// handleHeadBucket 检查存储桶是否存在
func (h *S3Handler) handleHeadBucket(w http.ResponseWriter, r *http.Request, bucketName string) {
	bucket, ok := h.bucketManager.GetBucket(bucketName)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// 虚拟存储桶也应该返回成功状态
	if bucket.IsVirtual() {
		w.WriteHeader(http.StatusOK)
		return
	}

	// 如果不是虚拟存储桶，拒绝客户端访问真实存储桶
	w.WriteHeader(http.StatusNotFound)
}

// handleCreateBucket 创建存储桶（虚拟实现）
func (h *S3Handler) handleCreateBucket(w http.ResponseWriter, r *http.Request, bucketName string) {
	// 检查是否已经存在同名存储桶
	if bucket, exists := h.bucketManager.GetBucket(bucketName); exists {
		// 如果是虚拟存储桶，检查是否已经有映射
		if bucket.IsVirtual() {
			// 虚拟存储桶不需要检查映射，文件级映射只在有文件时才创建
			h.sendS3Error(w, "BucketAlreadyExists", "The requested bucket name is not available", bucketName)
			return
		} else {
			// 如果是真实存储桶，返回已存在错误
			h.sendS3Error(w, "BucketAlreadyExists", "The requested bucket name is not available", bucketName)
			return
		}
	}

	// 检查是否为虚拟存储桶
	if requestedBucket, exists := h.bucketManager.GetBucket(bucketName); exists && requestedBucket.IsVirtual() {
		// 虚拟存储桶需要选择一个真实存储桶进行映射
		realBuckets := h.bucketManager.GetRealBuckets()
		if len(realBuckets) == 0 {
			h.sendS3Error(w, "InternalError", "No real buckets available for virtual bucket mapping", bucketName)
			return
		}

		// 简化：选择第一个可用的真实存储桶
		// 实际应用中可能需要更复杂的策略
		targetBucket := realBuckets[0]

		// 创建虚拟存储桶到真实存储桶的映射
		if err := h.storage.CreateVirtualBucketMapping(bucketName, "", targetBucket.Config.Name, ""); err != nil {
			h.sendS3Error(w, "InternalError", "Failed to create virtual bucket mapping", bucketName)
			return
		}
	}

	// 在负载均衡场景下，不真正创建bucket，只返回成功
	// 实际的bucket应该在配置中预先定义
	w.Header().Set("Location", "/"+bucketName)
	w.WriteHeader(http.StatusOK)
}

// handleDeleteBucket 删除存储桶（虚拟实现）
func (h *S3Handler) handleDeleteBucket(w http.ResponseWriter, r *http.Request, bucketName string) {
	// 检查存储桶是否存在
	bucket, exists := h.bucketManager.GetBucket(bucketName)
	if !exists {
		// 不存在的桶，返回成功（S3标准）
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// 虚拟存储桶需要删除映射关系
	if bucket.IsVirtual() {
		mappings, err := h.storage.GetVirtualBucketMappingsForBucket(bucketName)
		if err != nil {
			h.sendS3Error(w, "InternalError", "Failed to inspect bucket contents", bucketName)
			return
		}
		for _, mapping := range mappings {
			if mapping.ObjectKey != "" {
				h.sendS3Error(w, "BucketNotEmpty", "The bucket is not empty", bucketName)
				return
			}
		}
		// Only remove the bucket placeholder, never mappings published concurrently.
		if err := h.storage.DeleteVirtualBucketObjectMapping(bucketName, ""); err != nil {
			h.sendS3Error(w, "InternalError", "Failed to delete virtual bucket mapping", bucketName)
			return
		}
	}

	// 在负载均衡场景下，不真正删除真实bucket
	w.WriteHeader(http.StatusNoContent)
}
