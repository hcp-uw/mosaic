package transfer

import (
	"os"
	"path/filepath"
	"testing"
)

// A ShardDelete with a traversal hash used to RemoveAll outside the shard store
func TestDeleteLocalShards_RejectsTraversal(t *testing.T) {
	shardsDir := useTempShardsDir(t)
	victimDir := filepath.Join(filepath.Dir(shardsDir), "victim-"+filepath.Base(shardsDir))
	if err := os.MkdirAll(victimDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(victimDir) })
	sentinel := filepath.Join(victimDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}

	DeleteLocalShards("../" + filepath.Base(victimDir))

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("directory outside the shard store was deleted: %v", err)
	}
}

func TestStoreShardData_RejectsTraversal(t *testing.T) {
	shardsDir := useTempShardsDir(t)
	StoreShardData("../escape", "x", 1, 0, DataShards, TotalShards, []byte("data"))
	if _, err := os.Stat(filepath.Join(filepath.Dir(shardsDir), "escape")); err == nil {
		t.Fatal("StoreShardData wrote outside the shard store")
	}
}

func TestHasLocalShard(t *testing.T) {
	useTempShardsDir(t)
	hash := "abababababababababababababababababababababababababababababababab"
	if HasLocalShard(hash, 0) {
		t.Fatal("no shard written yet")
	}
	StoreShardData(hash, "x.txt", 10, 0, DataShards, TotalShards, []byte("data"))
	if !HasLocalShard(hash, 0) {
		t.Fatal("expected shard 0 to be present")
	}
	if HasLocalShard("../"+hash, 0) {
		t.Fatal("malformed hash must report false")
	}
}
