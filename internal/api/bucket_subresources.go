package api

import (
	"encoding/xml"
	"net/http"

	"github.com/gorilla/mux"
)

func (h *S3Handler) handleBucketVersioning(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["bucket"]
	if b, ok := h.bucketManager.GetBucket(name); !ok || !b.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", name)
		return
	}
	// Virtual buckets have never been versioned, regardless of backend settings.
	h.sendXMLResponse(w, http.StatusOK, struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Xmlns   string   `xml:"xmlns,attr"`
	}{Xmlns: s3Namespace})
}

func (h *S3Handler) handleBucketObjectLock(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["bucket"]
	if b, ok := h.bucketManager.GetBucket(name); !ok || !b.IsVirtual() {
		h.sendS3Error(w, "NoSuchBucket", "The specified bucket does not exist", name)
		return
	}
	h.sendS3Error(w, "ObjectLockConfigurationNotFoundError", "Object Lock configuration does not exist for this bucket", name)
}
