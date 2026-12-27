package api

import (
	"net/http"
	"sync/atomic"

	"github.com/DullJZ/s3-balance/internal/balancer"
	"github.com/DullJZ/s3-balance/internal/bucket"
	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/metrics"
	"github.com/DullJZ/s3-balance/internal/middleware"
	"github.com/DullJZ/s3-balance/internal/storage"
	"github.com/DullJZ/s3-balance/pkg/presigner"
	"github.com/gorilla/mux"
)

// S3Handler S3兼容的API处理器
type S3Handler struct {
	bucketManager *bucket.Manager
	balancer      *balancer.Balancer
	presigner     *presigner.Presigner
	storage       *storage.Service
	metrics       *metrics.Metrics
	settings      atomic.Value
	replication   replicaState
}

type handlerSettings struct {
	accessKey     string
	secretKey     string
	proxyMode     bool
	authRequired  bool
	allowSigV2    bool
	virtualHost   bool
	signatureHost string
}

// NewS3Handler 创建新的S3兼容API处理器
func NewS3Handler(
	bucketManager *bucket.Manager,
	balancer *balancer.Balancer,
	presigner *presigner.Presigner,
	storage *storage.Service,
	accessKey string,
	secretKey string,
	metrics *metrics.Metrics,
	proxyMode bool,
	authRequired bool,
	virtualHost bool,
	signatureHost string,
) *S3Handler {
	return NewS3HandlerWithConfig(bucketManager, balancer, presigner, storage, metrics, &config.S3APIConfig{
		AccessKey: accessKey, SecretKey: secretKey, ProxyMode: proxyMode,
		AuthRequired: authRequired, VirtualHost: virtualHost, Host: signatureHost,
	})
}

// NewS3HandlerWithConfig applies the same settings at startup and on reload.
func NewS3HandlerWithConfig(
	bucketManager *bucket.Manager,
	balancer *balancer.Balancer,
	presigner *presigner.Presigner,
	storage *storage.Service,
	metrics *metrics.Metrics,
	cfg *config.S3APIConfig,
) *S3Handler {
	handler := &S3Handler{
		bucketManager: bucketManager,
		balancer:      balancer,
		presigner:     presigner,
		storage:       storage,
		metrics:       metrics,
	}
	handler.UpdateS3APIConfig(cfg)
	return handler
}

// RegisterS3Routes 注册S3兼容的路由
func (h *S3Handler) RegisterS3Routes(router *mux.Router) {
	// Resolve bucket hosts before the public service root and path-style routes.
	// Host-style routes match the request's original path, so signature validation
	// sees the same host, path, and query that the client signed.
	hostRoutes := router.MatcherFunc(func(r *http.Request, match *mux.RouteMatch) bool {
		bucketName := h.virtualHostBucket(r)
		if bucketName == "" {
			return false
		}
		match.Vars = map[string]string{"bucket": bucketName}
		return true
	}).Subrouter()
	h.registerBucketRoutes(hostRoutes, false)
	// Never reinterpret a recognized host-style request as path-style.
	hostRoutes.NewRoute().Handler(http.NotFoundHandler())

	router.HandleFunc("/", h.handleListBuckets).Methods("GET")
	router.HandleFunc("/", h.handleOptions).Methods("OPTIONS")
	h.registerBucketRoutes(router.PathPrefix("/{bucket}").Subrouter(), true)
}

func (h *S3Handler) virtualHostBucket(r *http.Request) string {
	cfg := middleware.VirtualHostConfig{
		Enabled: h.virtualHostEnabled,
		BucketExists: func(name string) bool {
			if h.bucketManager == nil {
				return false
			}
			_, ok := h.bucketManager.GetBucket(name)
			return ok
		},
	}
	return cfg.ResolveBucket(r.Host)
}

// IsVirtualHostRequest lets callers keep global routes off bucket hostnames.
func (h *S3Handler) IsVirtualHostRequest(r *http.Request) bool {
	return h.virtualHostBucket(r) != ""
}

func (h *S3Handler) registerBucketRoutes(protected *mux.Router, pathStyle bool) {
	for _, resource := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"uploads", h.handleListMultipartUploads},
		{"versioning", h.handleBucketVersioning},
		{"object-lock", h.handleBucketObjectLock},
	} {
		match := func(r *http.Request, _ *mux.RouteMatch) bool { return r.URL.Query().Has(resource.name) }
		if pathStyle {
			protected.HandleFunc("", resource.handler).Methods(http.MethodGet).MatcherFunc(match)
		}
		protected.HandleFunc("/", resource.handler).Methods(http.MethodGet).MatcherFunc(match)
	}

	// Keep both /bucket and /bucket/ without redirects in path-style mode.
	if pathStyle {
		protected.HandleFunc("", h.handleDeleteObjects).Methods("POST").Queries("delete", "")
		protected.HandleFunc("", h.handleBucketOperations).Methods("GET", "HEAD", "PUT", "DELETE")
		protected.HandleFunc("", h.handleOptions).Methods("OPTIONS")
	}
	protected.HandleFunc("/", h.handleDeleteObjects).Methods("POST").Queries("delete", "")
	protected.HandleFunc("/", h.handleBucketOperations).Methods("GET", "HEAD", "PUT", "DELETE")
	protected.HandleFunc("/", h.handleOptions).Methods("OPTIONS")

	// Multipart upload operations - must be registered before generic object operations
	protected.HandleFunc("/{key:.*}", h.handleUploadPart).Methods("PUT").Queries("partNumber", "{partNumber:[0-9]+}", "uploadId", "{uploadId}")
	protected.HandleFunc("/{key:.*}", h.handleMultipartUpload).Methods("POST").Queries("uploads", "")
	protected.HandleFunc("/{key:.*}", h.handleListMultipartParts).Methods("GET").Queries("uploadId", "{uploadId}")
	protected.HandleFunc("/{key:.*}", h.handleCompleteMultipartUpload).Methods("POST").Queries("uploadId", "{uploadId}")
	protected.HandleFunc("/{key:.*}", h.handleAbortMultipartUpload).Methods("DELETE").Queries("uploadId", "{uploadId}")

	// Object operations - must be registered after multipart operations to avoid conflicts
	protected.HandleFunc("/{key:.*}", h.handleObjectOperations).Methods("GET", "HEAD", "PUT", "DELETE")
	protected.HandleFunc("/{key:.*}", h.handleOptions).Methods("OPTIONS")

	// 添加中间件
	protected.Use(h.accessLogMiddleware)
	auth := middleware.S3SignatureConfig{
		AllowSigV2:    func() bool { return h.loadSettings().allowSigV2 },
		Required:      h.authRequired,
		Credentials:   h.credentials,
		OnError:       h.handleAuthError,
		SignatureHost: h.signatureHost,
	}
	if !pathStyle {
		auth.SigV2Bucket = func(r *http.Request) string { return mux.Vars(r)["bucket"] }
	}
	protected.Use(middleware.S3Signature(auth))
}

func (h *S3Handler) handleOptions(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *S3Handler) loadSettings() handlerSettings {
	if v := h.settings.Load(); v != nil {
		return v.(handlerSettings)
	}
	return handlerSettings{}
}

func (h *S3Handler) virtualHostEnabled() bool {
	return h.loadSettings().virtualHost
}

func (h *S3Handler) authRequired() bool {
	return h.loadSettings().authRequired
}

func (h *S3Handler) credentials() (string, string) {
	s := h.loadSettings()
	return s.accessKey, s.secretKey
}

func (h *S3Handler) proxyModeEnabled() bool {
	return h.loadSettings().proxyMode
}

func (h *S3Handler) signatureHost() string {
	return h.loadSettings().signatureHost
}

func (h *S3Handler) UpdateS3APIConfig(cfg *config.S3APIConfig) {
	if cfg == nil {
		return
	}
	h.settings.Store(handlerSettings{
		accessKey:     cfg.AccessKey,
		secretKey:     cfg.SecretKey,
		proxyMode:     cfg.ProxyMode,
		authRequired:  cfg.AuthRequired,
		allowSigV2:    cfg.AllowSigV2,
		virtualHost:   cfg.VirtualHost,
		signatureHost: cfg.Host,
	})
}
