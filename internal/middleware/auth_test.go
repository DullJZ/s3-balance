package middleware

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/DullJZ/s3-validate/pkg/s3validate"
)

func TestSignatureErrorHidesProviderDetails(t *testing.T) {
	cause := errors.New("private credentials service detail")
	for _, err := range []error{cause, &s3validate.VerificationError{Kind: s3validate.ErrCredentialsProvider, Cause: cause}} {
		code, message, status := signatureError(err)
		if code != "InternalError" || status != http.StatusInternalServerError || strings.Contains(message, cause.Error()) {
			t.Fatalf("got %s %d %q", code, status, message)
		}
	}
}
