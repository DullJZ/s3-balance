package storage_test

import (
	"context"
	"slices"
	"testing"

	"github.com/DullJZ/s3-balance/internal/config"
	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
)

func TestListPendingMultipartUploads(t *testing.T) {
	err := database.Initialize(&config.DatabaseConfig{
		Type: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1,
		AutoMigrate: true, LogLevel: "silent",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := storage.NewService(database.DB)
	for _, row := range []struct{ bucket, key, id string }{
		{"logical-a", "b", "upload-b"},
		{"logical-a", "a", "upload-2"},
		{"logical-a", "folder/sub/deep", "upload-deep"},
		{"logical-a", "a", "upload-1"},
		{"logical-a", "folder/leaf", "upload-leaf"},
		{"logical-a", `pct%_\literal`, "upload-literal"},
		{"logical-a", `pctAA\not-literal`, "upload-wildcard"},
		{"logical-a", `Pct%_\wrong-case`, "upload-wrong-case"},
		{"logical-a", "closed", "upload-completed"},
		{"logical-b", "a", "upload-other"},
	} {
		if err := store.RecordBucketUploadSession(row.id, row.key, "shared-backend", row.bucket, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpdateUploadSession("upload-completed", 1, "completed"); err != nil {
		t.Fatal(err)
	}
	// Neither an apparently unique mapping nor two conflicting logical owners
	// can prove which bucket actually initiated a legacy upload.
	for _, key := range []string{"legacy-unique", "legacy-ambiguous"} {
		if err := store.RecordUploadSession(key, key, "shared-backend", 0); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateVirtualBucketMapping("logical-a", key, "shared-backend", key); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateVirtualBucketMapping("logical-b", "legacy-ambiguous", "shared-backend", "legacy-ambiguous"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, bucket          string
		opts                  storage.MultipartUploadListOptions
		uploads, prefixes     []string
		nextKey, nextUploadID string
		truncated             bool
	}{
		{
			name: "logical isolation, legacy omission and ordering", bucket: "logical-a",
			opts:    storage.MultipartUploadListOptions{MaxUploads: 1000},
			uploads: []string{"upload-wrong-case", "upload-1", "upload-2", "upload-b", "upload-leaf", "upload-deep", "upload-literal", "upload-wildcard"},
		},
		{
			name: "other owner on the same backend and key", bucket: "logical-b",
			opts: storage.MultipartUploadListOptions{MaxUploads: 1000}, uploads: []string{"upload-other"},
		},
		{
			name: "literal prefix", bucket: "logical-a",
			opts: storage.MultipartUploadListOptions{Prefix: `pct%_\`, MaxUploads: 1}, uploads: []string{"upload-literal"},
		},
		{
			name: "page splits uploads with the same key", bucket: "logical-a",
			opts: storage.MultipartUploadListOptions{Prefix: "a", MaxUploads: 1}, uploads: []string{"upload-1"},
			nextKey: "a", nextUploadID: "upload-1", truncated: true,
		},
		{
			name: "both markers resume within the same key", bucket: "logical-a",
			opts:    storage.MultipartUploadListOptions{KeyMarker: "a", UploadIDMarker: "upload-1", MaxUploads: 2},
			uploads: []string{"upload-2", "upload-b"}, nextKey: "b", nextUploadID: "upload-b", truncated: true,
		},
		{
			name: "key-only marker skips all uploads with that key", bucket: "logical-a",
			opts:    storage.MultipartUploadListOptions{KeyMarker: "a", Delimiter: "/", MaxUploads: 2},
			uploads: []string{"upload-b"}, prefixes: []string{"folder/"},
			nextKey: "folder/", truncated: true,
		},
		{
			name: "prefix next marker skips all grouped uploads", bucket: "logical-a",
			opts:    storage.MultipartUploadListOptions{KeyMarker: "folder/", Delimiter: "/", MaxUploads: 1},
			uploads: []string{"upload-literal"}, nextKey: `pct%_\literal`, nextUploadID: "upload-literal", truncated: true,
		},
		{
			name: "delimiter applies after prefix and may fill final page", bucket: "logical-a",
			opts:     storage.MultipartUploadListOptions{Prefix: "folder/", KeyMarker: "folder/leaf", Delimiter: "/", MaxUploads: 1},
			prefixes: []string{"folder/sub/"},
		},
		{
			name: "upload marker alone is ignored", bucket: "logical-a",
			opts:    storage.MultipartUploadListOptions{Prefix: "a", UploadIDMarker: "z", MaxUploads: 2},
			uploads: []string{"upload-1", "upload-2"},
		},
		{
			name: "zero capacity returns an empty page", bucket: "logical-a",
			opts: storage.MultipartUploadListOptions{MaxUploads: 0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := store.ListPendingMultipartUploads(context.Background(), tc.bucket, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, upload := range page.Uploads {
				ids = append(ids, upload.UploadID)
				if upload.CreatedAt.IsZero() {
					t.Errorf("upload %q has no initiation time", upload.UploadID)
				}
			}
			if !slices.Equal(ids, tc.uploads) || !slices.Equal(page.CommonPrefixes, tc.prefixes) {
				t.Errorf("page entries = %v / %v, want %v / %v", ids, page.CommonPrefixes, tc.uploads, tc.prefixes)
			}
			if page.IsTruncated != tc.truncated || page.NextKeyMarker != tc.nextKey || page.NextUploadIDMarker != tc.nextUploadID {
				t.Errorf("page markers = (%t, %q, %q), want (%t, %q, %q)", page.IsTruncated, page.NextKeyMarker, page.NextUploadIDMarker, tc.truncated, tc.nextKey, tc.nextUploadID)
			}
		})
	}
}
