package storage_test

import (
	"reflect"
	"testing"

	"github.com/DullJZ/s3-balance/internal/database"
	"github.com/DullJZ/s3-balance/internal/storage"
)

func checkReplicaStats(t *testing.T, s *storage.Service, global storage.ReplicaStats, buckets map[string]storage.ReplicaStats) {
	t.Helper()
	all, err := s.AllBucketReplicaStats()
	mustReplica(t, err)
	if !reflect.DeepEqual(all, buckets) {
		t.Fatalf("batch: got %+v, want %+v", all, buckets)
	}
	check := func(name string, want storage.ReplicaStats) {
		t.Helper()
		got, err := s.ReplicaStats(name)
		mustReplica(t, err)
		if got != want {
			t.Fatalf("stats for %q: got %+v, want %+v", name, got, want)
		}
	}
	check("", global)
	check("absent", storage.ReplicaStats{})
	for name, want := range buckets {
		check(name, want)
	}
}

func TestReplicaStatsAliasesAndCleanup(t *testing.T) {
	s := replicaStore(t)
	targets := targetsFor("shared")
	mustReplica(t, s.StageReplicas(targets))
	mustReplica(t, s.PublishReplicas("v", "key", targets, storage.Object{Size: 17}, ""))
	mustReplica(t, s.CreateVirtualBucketMapping("other", "key", "z", targets[0].Key))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "alias", "z", targets[0].Key))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "alias", "z", targets[0].Key))
	mustReplica(t, s.RecordObject("file", "old", 17, nil))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "legacy", "old", "file"))
	mustReplica(t, s.StageReplicas(targetsFor("upload")))
	one := storage.ReplicaStats{LogicalObjects: 1, LogicalBytes: 17, PhysicalObjects: 2, PhysicalBytes: 34,
		ReplicatedObjects: 1, CompleteObjects: 1, ReadyCopies: 2, ReplicaOverheadBytes: 17}
	v := storage.ReplicaStats{LogicalObjects: 3, LogicalBytes: 51, PhysicalObjects: 3, PhysicalBytes: 51,
		ReplicatedObjects: 2, CompleteObjects: 2, LegacyObjects: 1, ReadyCopies: 2, ReplicaOverheadBytes: 17}
	global := v
	global.LogicalObjects++
	global.LogicalBytes += 17
	global.ReplicatedObjects++
	global.CompleteObjects++
	global.StagedCopies = 2
	checkReplicaStats(t, s, global, map[string]storage.ReplicaStats{"v": v, "other": one})

	next := targetsFor("next")[:1]
	mustReplica(t, s.StageReplicas(next))
	mustReplica(t, s.PublishReplicas("v", "legacy", next, storage.Object{}, ""))
	jobs(t, s, 1)
	global, err := s.ReplicaStats("")
	mustReplica(t, err)
	if global.PendingCleanup != 1 || global.StagedCopies != 2 || global.CompleteObjects != 4 || global.ReadyCopies != 3 || global.PhysicalBytes != 34 {
		t.Fatalf("after replacement: %+v", global)
	}
	mustReplica(t, s.RecordObject("file", "old", 42, nil))
	jobs(t, s, 0)
	global, err = s.ReplicaStats("")
	mustReplica(t, err)
	if global.PendingCleanup != 0 || global.PhysicalBytes != 34 {
		t.Fatalf("reused legacy target: %+v", global)
	}
}

func TestReplicaStatsRegisteredCopies(t *testing.T) {
	s := replicaStore(t)
	targets := targetsFor("registered")
	mustReplica(t, s.StageReplicas(targets))
	mustReplica(t, s.PublishReplicas("v", "key", targets, storage.Object{Size: 7}, ""))
	backup := database.DB.Model(&storage.Object{}).Where("bucket_name = ?", "a")
	mustReplica(t, backup.Update("size", 5).Error)
	want := storage.ReplicaStats{LogicalObjects: 1, LogicalBytes: 7, PhysicalObjects: 2, PhysicalBytes: 12,
		ReplicatedObjects: 1, CompleteObjects: 1, ReadyCopies: 2, ReplicaOverheadBytes: 5}
	checkReplicaStats(t, s, want, map[string]storage.ReplicaStats{"v": want})
	mustReplica(t, database.DB.Where("bucket_name = ?", "a").Delete(&storage.Object{}).Error)
	want = storage.ReplicaStats{LogicalObjects: 1, LogicalBytes: 7, PhysicalObjects: 1, PhysicalBytes: 7,
		ReplicatedObjects: 1, ReadyCopies: 1}
	checkReplicaStats(t, s, want, map[string]storage.ReplicaStats{"v": want})
	mustReplica(t, database.DB.Where("bucket_name = ?", "z").Delete(&storage.Object{}).Error)
	checkReplicaStats(t, s, storage.ReplicaStats{}, map[string]storage.ReplicaStats{})
}

func TestReplicaStatsWithoutReplicaSchema(t *testing.T) {
	replicaStore(t)
	mustReplica(t, database.DB.Migrator().DropTable(&storage.Replica{}))
	s := storage.NewService(database.DB)
	mustReplica(t, s.RecordObject("file", "old", 8, nil))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "key", "old", "file"))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "alias", "old", "file"))
	mustReplica(t, s.CreateVirtualBucketMapping("v", "missing", "old", "absent"))
	want := storage.ReplicaStats{LogicalObjects: 2, LogicalBytes: 16, PhysicalObjects: 1, PhysicalBytes: 8, LegacyObjects: 2}
	checkReplicaStats(t, s, want, map[string]storage.ReplicaStats{"v": want})
}
