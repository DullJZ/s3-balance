package bucket

import (
	"math"
	"testing"

	"github.com/DullJZ/s3-balance/internal/config"
)

func TestCanStoreReplica(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int64
		edit func(*BucketInfo)
		want bool
	}{
		{"exact fit", 6, nil, true},
		{"over capacity", 7, nil, false},
		{"overflow", math.MaxInt64, nil, false},
		{"unlimited", math.MaxInt64, func(b *BucketInfo) { b.Config.MaxSizeBytes = 0 }, true},
		{"empty object", 0, nil, true},
		{"full", 0, func(b *BucketInfo) { b.UsedSize = 10 }, false},
		{"negative", -1, nil, false},
		{"disabled", 1, func(b *BucketInfo) { b.Config.Enabled = false }, false},
		{"virtual", 1, func(b *BucketInfo) { b.Config.Virtual = true }, false},
		{"unhealthy", 1, func(b *BucketInfo) { b.Available = false }, false},
		{"A exhausted", 1, func(b *BucketInfo) { b.SetOperationCount(OperationTypeA, 2) }, false},
		{"B exhausted", 1, func(b *BucketInfo) { b.SetOperationCount(OperationTypeB, 2) }, false},
		{"last operation", 1, func(b *BucketInfo) { b.RecordOperation(OperationTypeA) }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &BucketInfo{Config: config.BucketConfig{Enabled: true, MaxSizeBytes: 10, OperationLimits: config.OperationLimitConfig{TypeA: 2, TypeB: 2}}, Available: true, UsedSize: 4}
			if tt.edit != nil {
				tt.edit(b)
			}
			if got := b.CanStoreReplica(tt.size); got != tt.want {
				t.Fatalf("got %t, want %t", got, tt.want)
			}
		})
	}
}

func TestManagerReplicationReload(t *testing.T) {
	cfg := &config.Config{Buckets: []config.BucketConfig{
		{Name: "files", Enabled: true, Virtual: true, Replication: &config.ReplicationConfig{Primary: "a", Backups: []string{"b"}}},
		{Name: "a", Enabled: true, MaxSizeBytes: 10},
		{Name: "b", Enabled: false},
	}}
	cfg.SetDefaults()
	if _, err := NewManager(cfg, nil, nil); err == nil {
		t.Fatal("accepted disabled backup")
	}
	cfg.Buckets[2].Enabled = true
	m, err := NewManager(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	a, _ := m.GetBucket("a")
	a.UpdateUsedSize(6)
	a.RecordOperation(OperationTypeA)
	files, _ := m.GetBucket("files")
	files.UpdateUsedSize(2)
	r := cfg.Buckets[0].Replication
	r.Backups[0] = "a"
	if err := m.UpdateConfig(cfg); err == nil {
		t.Fatal("accepted duplicate target")
	}
	if files.Config.Replication.Backups[0] != "b" {
		t.Fatal("rejected update mutated live config")
	}
	r.Primary = "b"
	if err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	files, _ = m.GetBucket("files")
	if files.Config.Replication.Primary != "b" || files.GetUsedSize() != 2 {
		t.Fatal("virtual bucket config or usage incorrect")
	}
	if next, _ := m.GetBucket("a"); next != a || next.CanStoreReplica(5) {
		t.Fatal("unchanged backend reset")
	}
	cfg.Buckets[0].Replication = nil
	cfg.Buckets[1].OperationLimits.TypeA = 1
	if err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	files, _ = m.GetBucket("files")
	if files.Config.Replication != nil {
		t.Fatal("replication not removed")
	}
	a, _ = m.GetBucket("a")
	if a.GetUsedSize() != 6 || a.GetOperationCount(OperationTypeA) != 1 || a.CanStoreReplica(1) {
		t.Fatal("usage or operation limit not retained")
	}
}
