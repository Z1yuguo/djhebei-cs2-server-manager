package csm

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newTestPluginUpdater builds a PluginUpdater rooted at a temp directory,
// bypassing NewPluginUpdater's TmuxManager lookup (which needs a real CS2
// user on disk) since the backup/rollback helpers only care about RootDir
// and GameDir.
func newTestPluginUpdater(t *testing.T) *PluginUpdater {
	t.Helper()
	root := t.TempDir()
	return &PluginUpdater{
		RootDir: root,
		GameDir: filepath.Join(root, "game_files", "game"),
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func TestBackupCurrentPluginsSkipsWhenAddonsMissingOrEmpty(t *testing.T) {
	up := newTestPluginUpdater(t)
	addonsDir := filepath.Join(up.GameDir, "csgo", "addons")

	var buf logBuf
	if err := up.backupCurrentPlugins(&buf, addonsDir); err != nil {
		t.Fatalf("backupCurrentPlugins() on missing dir: %v", err)
	}
	if entries, _ := os.ReadDir(up.pluginBackupsDir()); len(entries) != 0 {
		t.Fatalf("expected no backups for missing addons dir, got %d", len(entries))
	}

	if err := os.MkdirAll(addonsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := up.backupCurrentPlugins(&buf, addonsDir); err != nil {
		t.Fatalf("backupCurrentPlugins() on empty dir: %v", err)
	}
	if entries, _ := os.ReadDir(up.pluginBackupsDir()); len(entries) != 0 {
		t.Fatalf("expected no backups for empty addons dir, got %d", len(entries))
	}
}

func TestBackupCurrentPluginsSnapshotsFilesAndManifest(t *testing.T) {
	up := newTestPluginUpdater(t)
	addonsDir := filepath.Join(up.GameDir, "csgo", "addons")
	writeFile(t, filepath.Join(addonsDir, "counterstrikesharp", "marker.txt"), "v1")

	manifest := pluginVersionManifest{
		Metamod:            "2.0.0-git1411",
		CounterStrikeSharp: "v1.0.374",
		MatchZy:            "1.4.24",
		CapturedAt:         time.Now(),
	}
	if err := writeVersionManifest(up.versionManifestPath(), manifest); err != nil {
		t.Fatalf("writeVersionManifest: %v", err)
	}

	var buf logBuf
	if err := up.backupCurrentPlugins(&buf, addonsDir); err != nil {
		t.Fatalf("backupCurrentPlugins: %v", err)
	}

	backups, err := ListPluginBackupsIn(up)
	if err != nil {
		t.Fatalf("listPluginBackupsIn: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %d", len(backups))
	}
	b := backups[0]
	if !b.HasManifest {
		t.Fatalf("expected backup to carry the manifest recorded before the update")
	}
	if b.Manifest.Metamod != manifest.Metamod || b.Manifest.CounterStrikeSharp != manifest.CounterStrikeSharp {
		t.Fatalf("backup manifest = %+v, want %+v", b.Manifest, manifest)
	}
	restoredFile := filepath.Join(b.Path, "addons", "counterstrikesharp", "marker.txt")
	data, err := os.ReadFile(restoredFile)
	if err != nil {
		t.Fatalf("expected snapshot file at %s: %v", restoredFile, err)
	}
	if string(data) != "v1" {
		t.Fatalf("snapshot file content = %q, want %q", data, "v1")
	}
}

func TestPruneOldPluginBackupsKeepsOnlyMostRecent(t *testing.T) {
	up := newTestPluginUpdater(t)
	backupsRoot := up.pluginBackupsDir()

	// Create more than MaxPluginBackups snapshots with sortable timestamp names.
	total := MaxPluginBackups + 3
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < total; i++ {
		name := base.Add(time.Duration(i) * time.Hour).Format("20060102-150405")
		writeFile(t, filepath.Join(backupsRoot, name, "addons", "keep.txt"), "x")
	}

	var buf logBuf
	up.pruneOldPluginBackups(&buf)

	entries, err := os.ReadDir(backupsRoot)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != MaxPluginBackups {
		t.Fatalf("expected %d backups after pruning, got %d", MaxPluginBackups, len(entries))
	}
	// The oldest entries should be the ones removed - the earliest remaining
	// backup name should be lexically greater than or equal to the (total -
	// MaxPluginBackups)-th generated timestamp.
	wantOldestKept := base.Add(time.Duration(total-MaxPluginBackups) * time.Hour).Format("20060102-150405")
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	found := false
	for _, n := range names {
		if n == wantOldestKept {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected oldest kept backup %q among %v", wantOldestKept, names)
	}
}

func TestListPluginBackupsOrdersNewestFirst(t *testing.T) {
	up := newTestPluginUpdater(t)
	backupsRoot := up.pluginBackupsDir()

	older := "20260101-000000"
	newer := "20260102-000000"
	writeFile(t, filepath.Join(backupsRoot, older, "addons", "a.txt"), "old")
	writeFile(t, filepath.Join(backupsRoot, newer, "addons", "a.txt"), "new")
	// A directory without an addons/ subfolder should be ignored - it's not a
	// valid snapshot (e.g. left over from manual poking around).
	writeFile(t, filepath.Join(backupsRoot, "20260103-000000", "not-addons.txt"), "ignore me")

	backups, err := ListPluginBackupsIn(up)
	if err != nil {
		t.Fatalf("listPluginBackupsIn: %v", err)
	}
	if len(backups) != 2 {
		t.Fatalf("expected 2 valid backups, got %d: %+v", len(backups), backups)
	}
	if backups[0].ID != newer || backups[1].ID != older {
		t.Fatalf("backups not ordered newest-first: got [%s, %s]", backups[0].ID, backups[1].ID)
	}
}

func TestRollbackPluginsRestoresChosenBackup(t *testing.T) {
	up := newTestPluginUpdater(t)
	addonsDir := filepath.Join(up.GameDir, "csgo", "addons")

	// First "update": stage v1, then back it up as if a second update were
	// about to replace it.
	writeFile(t, filepath.Join(addonsDir, "counterstrikesharp", "marker.txt"), "v1")
	v1Manifest := pluginVersionManifest{Metamod: "2.0.0-git1411", CounterStrikeSharp: "v1.0.370", MatchZy: "1.4.20"}
	if err := writeVersionManifest(up.versionManifestPath(), v1Manifest); err != nil {
		t.Fatalf("writeVersionManifest v1: %v", err)
	}
	var buf logBuf
	if err := up.backupCurrentPlugins(&buf, addonsDir); err != nil {
		t.Fatalf("backupCurrentPlugins: %v", err)
	}

	// Simulate the broken update that replaced v1 with v2 and its own manifest.
	if err := os.RemoveAll(addonsDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	writeFile(t, filepath.Join(addonsDir, "counterstrikesharp", "marker.txt"), "v2-broken")
	v2Manifest := pluginVersionManifest{Metamod: "2.0.0-git1466", CounterStrikeSharp: "v1.0.374", MatchZy: "1.4.24"}
	if err := writeVersionManifest(up.versionManifestPath(), v2Manifest); err != nil {
		t.Fatalf("writeVersionManifest v2: %v", err)
	}

	out, err := rollbackPluginsIn(up, "")
	if err != nil {
		t.Fatalf("rollbackPluginsIn: %v\noutput:\n%s", err, out)
	}

	data, err := os.ReadFile(filepath.Join(addonsDir, "counterstrikesharp", "marker.txt"))
	if err != nil {
		t.Fatalf("expected restored marker.txt: %v", err)
	}
	if string(data) != "v1" {
		t.Fatalf("restored marker.txt = %q, want %q (rollback should bring back v1, not leave v2)", data, "v1")
	}

	restoredManifest, ok := readVersionManifest(up.versionManifestPath())
	if !ok {
		t.Fatalf("expected version manifest to be restored")
	}
	if restoredManifest.CounterStrikeSharp != v1Manifest.CounterStrikeSharp {
		t.Fatalf("restored manifest CSS version = %q, want %q", restoredManifest.CounterStrikeSharp, v1Manifest.CounterStrikeSharp)
	}
}

func TestRollbackPluginsErrorsWhenNoBackupsExist(t *testing.T) {
	up := newTestPluginUpdater(t)
	if _, err := rollbackPluginsIn(up, ""); err == nil {
		t.Fatal("expected an error when no backups exist yet")
	}
}

// logBuf is a minimal io.Writer sink for tests that don't care about log
// output, only side effects.
type logBuf struct {
	data []byte
}

func (b *logBuf) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}
