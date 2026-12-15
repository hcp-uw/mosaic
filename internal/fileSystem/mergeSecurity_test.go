package fileSystem

import (
	"math"
	"strings"
	"testing"
)

// An attacker swaps in its own key for the victim's user ID and signs a max-seq tombstone
func TestMerge_ForeignKeyCannotTombstoneVictim(t *testing.T) {
	victim := makeTestKeyPair(t)
	attacker := makeTestKeyPair(t)
	victimID := testAccountID(t, victim)

	local := emptyManifest()
	if err := RecordFileAdd(&local, victimID, "victim", testFile("thesis.pdf", hashA), victim); err != nil {
		t.Fatal(err)
	}

	forged := emptyManifest()
	attackerKeyDER, _ := PublicKeyBytes(attacker.Public)
	tombstone := &FileRecord{ContentHash: hashA, Seq: math.MaxUint64, Deleted: true}
	if err := signRecord(victimID, tombstone, attacker.Private); err != nil {
		t.Fatal(err)
	}
	forged.Users[victimID] = &UserState{UserID: victimID, PublicKey: attackerKeyDER, Records: map[string]*FileRecord{hashA: tombstone}}

	merged, changed := MergeNetworkManifest(local, forged)
	if changed {
		t.Fatal("forged manifest must not change local state")
	}
	victimMetaKey := MetaKeyFromKP(victim)
	if files := GetUserFiles(merged, victimID, &victimMetaKey); len(files) != 1 {
		t.Fatalf("victim file should still be live, got %v", files)
	}
}

// A fresh key can't claim a user ID it doesn't hash to, even for a user we haven't seen
func TestMerge_RejectsUserIDNotDerivedFromKey(t *testing.T) {
	attacker := makeTestKeyPair(t)
	remote := emptyManifest()
	squattedID := testAccountID(t, attacker) + 1
	if err := RecordFileAdd(&remote, squattedID, "squatter", testFile("a.txt", hashA), attacker); err != nil {
		t.Fatal(err)
	}
	merged, changed := MergeNetworkManifest(emptyManifest(), remote)
	if changed || UserExistsInNetwork(merged, squattedID) {
		t.Fatal("user whose ID does not match its key must be dropped")
	}
}

// A validly signed record whose hash is a path must never be stored
func TestMerge_RejectsPathContentHash(t *testing.T) {
	attacker := makeTestKeyPair(t)
	attackerID := testAccountID(t, attacker)
	remote := emptyManifest()
	traversal := "../../../Documents"
	if err := RecordFileAdd(&remote, attackerID, "attacker", testFile("x", traversal), attacker); err != nil {
		t.Fatal(err)
	}
	merged, _ := MergeNetworkManifest(emptyManifest(), remote)
	if user := merged.Users[attackerID]; user != nil && user.Records[traversal] != nil {
		t.Fatal("traversal content hash was merged")
	}
}

func TestMerge_ShardMapRejectsBadHashAndBoundsHolders(t *testing.T) {
	remote := emptyManifest()
	remote.ShardMap["../../etc"] = &ShardLocations{Holders: map[int][]string{0: {"node"}}}
	holders := make([]string, 0, maxHoldersPerShard+10)
	for index := 0; index < maxHoldersPerShard+10; index++ {
		holders = append(holders, strings.Repeat("n", index+1))
	}
	remote.ShardMap[hashA] = &ShardLocations{Holders: map[int][]string{0: holders, -1: {"x"}, 9999: {"y"}}}

	merged, _ := MergeNetworkManifest(emptyManifest(), remote)
	if merged.ShardMap["../../etc"] != nil {
		t.Fatal("bad shard map key was merged")
	}
	location := merged.ShardMap[hashA]
	if location == nil || len(location.Holders[0]) != maxHoldersPerShard {
		t.Fatalf("expected holders capped at %d, got %v", maxHoldersPerShard, location)
	}
	if location.Holders[-1] != nil || location.Holders[9999] != nil {
		t.Fatal("out-of-range shard indexes were merged")
	}
}

func TestIsValidContentHash(t *testing.T) {
	cases := map[string]bool{
		hashA:                           true,
		strings.Repeat("A", 64):         false,
		strings.Repeat("a", 63):         false,
		"../" + strings.Repeat("a", 61): false,
		"":                              false,
	}
	for input, want := range cases {
		if got := IsValidContentHash(input); got != want {
			t.Errorf("IsValidContentHash(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestIsSafeFileName(t *testing.T) {
	cases := map[string]bool{
		"notes.md":                 true,
		"photo 2026.jpg":           true,
		"émoji 📷.png":              true,
		"":                         false,
		".":                        false,
		"..":                       false,
		"../.zshrc":                false,
		"a/b":                      false,
		"a\\b":                     false,
		"nul\x00byte":              false,
		".mosaic-manifest.json":    false,
		".mosaic-network-manifest": false,
		".shards":                  false,
		strings.Repeat("x", 256):   false,
	}
	for input, want := range cases {
		if got := IsSafeFileName(input); got != want {
			t.Errorf("IsSafeFileName(%q) = %v, want %v", input, got, want)
		}
	}
}
