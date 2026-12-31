package quarantine

import (
	"encoding/json"
	"errors"
	"media-decision/internal/protocol"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDryRunDoesNotCreateDirs(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sub", "a.jpg")
	writeFile(t, p, "x")
	m := New()
	res, err := m.Trash(root, "drybatch", []protocol.TrashRequestItem{{Path: p, Reason: "x"}}, true)
	if err != nil || !res.OK || len(res.Results) != 1 || !res.Results[0].OK || !res.Results[0].DryRun {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(root, m.TrashName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trash root should not exist after dry run: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("source should remain: %v", err)
	}
	if res.Results[0].PlannedTrashPath == "" {
		t.Fatal("missing planned trash path")
	}
}

func TestOriginalPathEscapeRejected(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(filepath.Dir(root), "escape-target.jpg")
	_ = os.Remove(outside)
	m := New()
	dir := filepath.Join(root, m.TrashName, "b1")
	writeFile(t, filepath.Join(dir, "a.jpg"), "parked")
	trashPath := filepath.Join(dir, "a.jpg")
	man := protocol.TrashManifest{BatchID: "b1", Root: root, Entries: []protocol.TrashEntry{{
		ID: "e1", OriginalPath: outside, RelPath: "a.jpg", TrashPath: trashPath, Status: "active",
	}}}
	if err := save(dir, man); err != nil {
		t.Fatal(err)
	}
	// Caller tries to smuggle a safe original path; manifest path must win and fail validation.
	if _, _, err := m.Restore(root, "b1", protocol.TrashEntry{TrashPath: trashPath, OriginalPath: filepath.Join(root, "ok.jpg")}); err == nil {
		t.Fatal("expected escape original path to be rejected")
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside path must not be created: %v", err)
	}
	if _, err := os.Stat(trashPath); err != nil {
		t.Fatalf("trash file must remain: %v", err)
	}
	// Trash path outside batch dir rejected.
	bad := filepath.Join(root, "elsewhere.jpg")
	writeFile(t, bad, "x")
	if _, _, err := m.Restore(root, "b1", protocol.TrashEntry{TrashPath: bad}); err == nil {
		t.Fatal("expected invalid trash path error")
	}
	// Status not active rejected.
	man.Entries[0].Status = "restored"
	if err := save(dir, man); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Restore(root, "b1", protocol.TrashEntry{TrashPath: trashPath}); err == nil {
		t.Fatal("expected inactive entry error")
	}
	// Trash API rejects paths outside root.
	res, err := m.Trash(root, "b2", []protocol.TrashRequestItem{{Path: outside}}, false)
	if err != nil || res.Results[0].OK {
		t.Fatalf("outside file must be rejected: %+v %v", res, err)
	}
}

func TestLegacyManifestCompat(t *testing.T) {
	root := t.TempDir()
	m := New()
	dir := filepath.Join(root, m.TrashName, "legacy-1")
	trashPath := filepath.Join(dir, "pics", "b.jpg")
	writeFile(t, trashPath, "legacy-bytes")
	orig := filepath.Join(root, "pics", "b.jpg")
	legacy := map[string]any{
		"batch_id":   "legacy-1",
		"root":       root,
		"created_at": "2025-01-01T00:00:00+00:00",
		"entries": []any{map[string]any{
			"id":            "abc",
			"original_path": orig,
			"rel_path":      "pics/b.jpg",
			"trash_path":    trashPath,
			"size":          len("legacy-bytes"),
			"reason":        "dup",
			"match_score":   nil,
			"status":        "active",
			"trashed_at":    "2025-01-01T00:00:00+00:00",
		}},
	}
	b, _ := json.MarshalIndent(legacy, "", " ")
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0644); err != nil {
		t.Fatal(err)
	}
	list, err := m.List(root)
	if err != nil || len(list) != 1 || !list[0].Exists || list[0].BatchID != "legacy-1" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	dest, renamed, err := m.Restore(root, "legacy-1", protocol.TrashEntry{TrashPath: trashPath})
	if err != nil || renamed || dest != orig {
		t.Fatalf("dest=%q renamed=%v err=%v", dest, renamed, err)
	}
	if got, _ := os.ReadFile(orig); string(got) != "legacy-bytes" {
		t.Fatalf("content mismatch: %q", got)
	}
}

func TestRestoreConflictAndNestedCleanup(t *testing.T) {
	root := t.TempDir()
	m := New()
	orig := filepath.Join(root, "a.jpg")
	writeFile(t, orig, "old")
	res, err := m.Trash(root, "b1", []protocol.TrashRequestItem{{Path: orig, Reason: "x"}}, false)
	if err != nil || !res.Results[0].OK {
		t.Fatalf("%+v %v", res, err)
	}
	writeFile(t, orig, "new")
	trashPath := res.Results[0].TrashPath
	dest, renamed, err := m.Restore(root, "b1", protocol.TrashEntry{TrashPath: trashPath})
	want := filepath.Join(root, "a (1).jpg")
	if err != nil || !renamed || dest != want {
		t.Fatalf("dest=%q renamed=%v err=%v", dest, renamed, err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "old" {
		t.Fatal("restored content wrong")
	}
	if got, _ := os.ReadFile(orig); string(got) != "new" {
		t.Fatal("existing file overwritten")
	}
	// Restoring the same (now inactive) entry must fail.
	if _, _, err := m.Restore(root, "b1", protocol.TrashEntry{TrashPath: trashPath}); err == nil {
		t.Fatal("expected inactive entry error")
	}

	// Nested subdir restore cleans empty trash subdirs.
	nested := filepath.Join(root, "deep", "dir", "c.jpg")
	writeFile(t, nested, "nested")
	res2, err := m.Trash(root, "b2", []protocol.TrashRequestItem{{Path: nested}}, false)
	if err != nil || !res2.Results[0].OK {
		t.Fatalf("%+v %v", res2, err)
	}
	batchDir := filepath.Join(root, m.TrashName, "b2")
	if _, err := os.Stat(filepath.Join(batchDir, "deep", "dir")); err != nil {
		t.Fatalf("nested trash dir should exist: %v", err)
	}
	if _, _, err := m.Restore(root, "b2", protocol.TrashEntry{TrashPath: res2.Results[0].TrashPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(batchDir, "deep")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty nested trash dirs should be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(batchDir, "manifest.json")); err != nil {
		t.Fatalf("manifest should remain: %v", err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Fatalf("restored nested file missing: %v", err)
	}

	// Purge reports freed bytes, and purging a missing file succeeds with 0.
	res3, err := m.Trash(root, "b3", []protocol.TrashRequestItem{{Path: nested}}, false)
	if err != nil || !res3.Results[0].OK {
		t.Fatalf("%+v %v", res3, err)
	}
	freed, err := m.Purge(root, "b3", protocol.TrashEntry{TrashPath: res3.Results[0].TrashPath})
	if err != nil || freed != int64(len("nested")) {
		t.Fatalf("freed=%d err=%v", freed, err)
	}
	writeFile(t, nested, "nested")
	res4, err := m.Trash(root, "b4", []protocol.TrashRequestItem{{Path: nested}}, false)
	if err != nil || !res4.Results[0].OK {
		t.Fatalf("%+v %v", res4, err)
	}
	// Remove underlying trash file before purge to simulate already-missing file.
	if err := os.Remove(res4.Results[0].TrashPath); err != nil {
		t.Fatal(err)
	}
	freed, err = m.Purge(root, "b4", protocol.TrashEntry{TrashPath: res4.Results[0].TrashPath})
	if err != nil || freed != 0 {
		t.Fatalf("missing purge freed=%d err=%v", freed, err)
	}
}
