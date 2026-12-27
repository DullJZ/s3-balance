package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/DullJZ/s3-validate/pkg/s3validate"
)

// S3SignatureConfig controls S3 signature validation.
type S3SignatureConfig struct {
	Required      func() bool
	AllowSigV2    func() bool
	SigV2Bucket   func(*http.Request) string
	Credentials   func() (string, string)
	OnError       func(http.ResponseWriter, *http.Request, string, string, string)
	SignatureHost func() string // 用于签名验证的Host（为空则使用请求的Host）
}

// credentialsProvider implements s3validate.CredentialsProvider interface.
type credentialsProvider struct {
	getCredentials func() (string, string)
}

func (p *credentialsProvider) SecretKey(ctx context.Context, accessKey string) (string, error) {
	if p.getCredentials == nil {
		return "", s3validate.ErrCredentialsProvider
	}
	expectedAccessKey, secretKey := p.getCredentials()
	if accessKey != expectedAccessKey {
		return "", s3validate.ErrInvalidAccessKey
	}
	return secretKey, nil
}

// S3Signature enforces AWS Signature V4 and optionally V2 authentication when required.
func S3Signature(cfg S3SignatureConfig) func(http.Handler) http.Handler {
	credentials := &credentialsProvider{getCredentials: cfg.Credentials}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			required := false
			if cfg.Required != nil {
				required = cfg.Required()
			}
			if !required {
				next.ServeHTTP(w, r)
				return
			}

			// A configured host override affects verification only, never routing or logs.
			verificationRequest := r
			if cfg.SignatureHost != nil {
				if signatureHost := cfg.SignatureHost(); signatureHost != "" {
					verificationRequest = r.WithContext(r.Context())
					verificationRequest.Host = signatureHost
				}
			}

			verifier := s3validate.Verifier{
				Credentials: credentials,
				AllowSigV2:  cfg.AllowSigV2 != nil && cfg.AllowSigV2(),
				SigV2Bucket: cfg.SigV2Bucket,
			}
			_, err := verifier.Verify(r.Context(), verificationRequest)
			if err != nil {
				code, message, status := signatureError(err)
				if cfg.OnError != nil {
					cfg.OnError(w, r, code, message, "")
				} else {
					http.Error(w, message, status)
				}
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// Keep diagnostic details from credential providers and parsers out of S3 responses.
func signatureError(err error) (code, message string, status int) {
	var failure *s3validate.VerificationError
	if errors.As(err, &failure) {
		switch failure.Kind {
		case s3validate.ErrMissingSignature:
			return "AccessDenied", "Access Denied", http.StatusForbidden
		case s3validate.ErrInvalidAccessKey:
			return "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.", http.StatusForbidden
		case s3validate.ErrSignatureMismatch:
			return "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.", http.StatusForbidden
		case s3validate.ErrExpired:
			return "AccessDenied", "Request has expired", http.StatusForbidden
		case s3validate.ErrClockSkew:
			return "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.", http.StatusForbidden
		case s3validate.ErrInvalidExpires:
			return "AuthorizationQueryParametersError", "Missing or invalid request expiration.", http.StatusBadRequest
		case s3validate.ErrInvalidDate:
			code = "AuthorizationHeaderMalformed"
			if failure.Source == s3validate.SignatureSourceQuery {
				code = "AuthorizationQueryParametersError"
			}
			return code, "Missing or invalid request date.", http.StatusBadRequest
		case s3validate.ErrMalformedHeader:
			return "AuthorizationHeaderMalformed", "The authorization header is malformed.", http.StatusBadRequest
		case s3validate.ErrMalformedQuery:
			return "AuthorizationQueryParametersError", "The authorization query parameters are malformed.", http.StatusBadRequest
		}
	}
	return "InternalError", "We encountered an internal error. Please try again.", http.StatusInternalServerError
}

// TokenAuthMiddleware 创建Token认证中间件，用于管理API
func TokenAuthMiddleware(validToken string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 从Authorization头中提取token
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				w.Header().Set("Content-Type", "application/json")
				http.Error(w, `{"error": "missing authorization header"}`, http.StatusUnauthorized)
				return
			}

			// 支持两种格式：
			// 1. Bearer <token>
			// 2. <token>
			token := authHeader
			if strings.HasPrefix(authHeader, "Bearer ") {
				token = strings.TrimPrefix(authHeader, "Bearer ")
			}

			// 验证token
			if token != validToken {
				w.Header().Set("Content-Type", "application/json")
				http.Error(w, `{"error": "invalid token"}`, http.StatusUnauthorized)
				return
			}

			// 继续处理请求
			next.ServeHTTP(w, r)
		})
	}
}
