package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const replicationYAML = `buckets:
  - name: files
    virtual: true
    enabled: true
    replication: {primary: store-a, backups: [store-b, store-c]}
  - {name: store-a, enabled: true, endpoint: local, access_key_id: test, secret_access_key: test}
  - {name: store-b, enabled: true, endpoint: local, access_key_id: test, secret_access_key: test}
  - {name: store-c, enabled: true, endpoint: local, access_key_id: test, secret_access_key: test}
`

func TestValidateReplication(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func([]BucketConfig)
	}{
		{"real source", func(b []BucketConfig) { b[0].Virtual = false }},
		{"empty primary", func(b []BucketConfig) { b[0].Replication.Primary = " " }},
		{"no backups", func(b []BucketConfig) { b[0].Replication.Backups = nil }},
		{"missing primary", func(b []BucketConfig) { b[0].Replication.Primary = "missing" }},
		{"missing backup", func(b []BucketConfig) { b[0].Replication.Backups[0] = "missing" }},
		{"disabled", func(b []BucketConfig) { b[1].Enabled = false }},
		{"virtual", func(b []BucketConfig) { b[2].Virtual = true }},
		{"self", func(b []BucketConfig) { b[0].Replication.Primary = "files" }},
		{"duplicate primary", func(b []BucketConfig) { b[0].Replication.Backups[0] = "a" }},
		{"duplicate backup", func(b []BucketConfig) { b[0].Replication.Backups = []string{"b", "b"} }},
		{"ambiguous name", func(b []BucketConfig) { b[3].Name = "b" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Buckets: []BucketConfig{{Name: "files", Virtual: true, Enabled: true, Replication: &ReplicationConfig{Primary: "a", Backups: []string{"b"}}}, {Name: "a", Enabled: true}, {Name: "b", Enabled: true}, {Name: "c", Enabled: true}}}
			tt.edit(cfg.Buckets)
			if err := cfg.ValidateReplication(); err == nil {
				t.Fatal("accepted invalid replication")
			}
			cfg.Buckets[0].Replication = nil
			if err := cfg.ValidateReplication(); err != nil {
				t.Fatalf("unexpected validation without replication: %v", err)
			}
		})
	}
}

func TestReplicationLoadReloadAndAPI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invalid := strings.Replace(replicationYAML, "primary: store-a", "primary: store-b", 1)
	write(invalid)
	if _, err := Load(path); err == nil {
		t.Fatal("accepted invalid file")
	}
	write(replicationYAML)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{configFile: path, config: cfg}
	check := func(c *Config, want ...string) {
		t.Helper()
		r := c.Buckets[0].Replication
		if r == nil || r.Primary != "store-a" || !slices.Equal(r.Backups, want) {
			t.Fatalf("unexpected replication: %+v", r)
		}
	}
	write(invalid)
	m.reloadConfig()
	check(m.GetConfig(), "store-b", "store-c")
	write(strings.Replace(replicationYAML, "[store-b, store-c]", "[store-c]", 1))
	m.reloadConfig()
	candidate := m.GetConfig()
	check(candidate, "store-c")
	candidate.Buckets[0].Replication.Backups[0] = "store-a"
	if err := m.UpdateConfig(candidate); err == nil {
		t.Fatal("accepted invalid API update")
	}
	check(m.GetConfig(), "store-c")
	disk, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	check(disk, "store-c")
	candidate.Buckets[0].Replication.Backups[0] = "store-b"
	if err := m.UpdateConfig(candidate); err != nil {
		t.Fatal(err)
	}
	candidate.Buckets[0].Replication.Primary = "changed"
	check(m.GetConfig(), "store-b")
	disk, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	check(disk, "store-b")
}
