package csm

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// PluginBackupsDirName is the subdirectory under a PluginUpdater's RootDir
// where snapshots of the addons tree are kept before each plugin update, so
// a broken update can be rolled back to the versions that were running
// before it.
const PluginBackupsDirName = "plugin_backups"

// MaxPluginBackups caps how many snapshots are retained under
// PluginBackupsDirName; the oldest are pruned after each new backup.
const MaxPluginBackups = 5

// PluginUpdater describes where plugin assets live on disk.
type PluginUpdater struct {
	RootDir      string
	GameDir      string
	OverridesDir string
	TempDir      string
}

type metamodReleaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type metamodRelease struct {
	TagName     string                `json:"tag_name"`
	Prerelease  bool                  `json:"prerelease"`
	PublishedAt string                `json:"published_at"`
	CreatedAt   string                `json:"created_at"`
	Assets      []metamodReleaseAsset `json:"assets"`
}

// NewPluginUpdater discovers the game_files and overrides directories.
// Overrides are stored in the CS2 user's home directory for easier access.
// Temporary files are stored in /tmp to avoid creating root-owned files in user directories.
func NewPluginUpdater() *PluginUpdater {
	root := ResolveRoot()

	// Try to get the CS2 user for overrides location
	overridesDir := ""
	tempDir := ""
	if mgr, err := NewTmuxManager(); err == nil && mgr.CS2User != "" {
		// Overrides are in the CS2 user's home directory
		overridesDir = filepath.Join("/home", mgr.CS2User, "overrides", "game")
		// Temp files go to /tmp with user-specific directory to avoid conflicts
		tempDir = filepath.Join(os.TempDir(), fmt.Sprintf("csm-plugin-downloads-%s", mgr.CS2User))
	} else {
		// Fallback to old location if we can't detect the user
		overridesDir = filepath.Join(root, "overrides", "game")
		// Use system temp directory with a generic name
		tempDir = filepath.Join(os.TempDir(), "csm-plugin-downloads")
	}

	return &PluginUpdater{
		RootDir:      root,
		GameDir:      filepath.Join(root, "game_files", "game"),
		OverridesDir: overridesDir,
		TempDir:      tempDir,
	}
}

// CheckDiskSpaceForPluginUpdate checks if there's sufficient disk space
// for plugin updates. It ensures the directory exists before checking,
// and requires at least 1GB of free space.
func CheckDiskSpaceForPluginUpdate(gameDir string) error {
	// Ensure the directory exists before checking disk space
	if err := os.MkdirAll(gameDir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", gameDir, err)
	}

	// Check disk space using the filesystem that contains the directory
	var stat syscall.Statfs_t
	if err := syscall.Statfs(gameDir, &stat); err != nil {
		return fmt.Errorf("failed to check disk space at %s: %w", gameDir, err)
	}

	// Calculate free space in GB
	blockSize := float64(stat.Bsize)
	freeGB := (float64(stat.Bavail) * blockSize) / (1024 * 1024 * 1024)

	// Require at least 1GB of free space for plugin updates
	const minRequiredGB = 1.0
	if freeGB < minRequiredGB {
		return fmt.Errorf("insufficient disk space: %.2f GB free, need at least %.2f GB", freeGB, minRequiredGB)
	}

	return nil
}

// UpdatePlugins downloads and stages the latest Metamod:Source,
// CounterStrikeSharp, MatchZy (enhanced if available) and WeaponPaints (plus
// its required libraries) plugins into game_files/, then applies overrides.
// This function is protected by a mutex to prevent concurrent updates.
func UpdatePlugins() (string, error) {
	var result string
	var resultErr error

	err := withPluginUpdateLock(func() error {
		up := NewPluginUpdater()
		var buf bytes.Buffer
		var w io.Writer = &buf

		// When CSM_PLUGINS_LOG is set (used by the TUI install wizard), mirror
		// plugin update output into that file so the UI can show a live tail
		// including HTTP download progress.
		if logPath := strings.TrimSpace(os.Getenv("CSM_PLUGINS_LOG")); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				defer func() {
					if err := f.Close(); err != nil {
						fmt.Fprintf(os.Stderr, "CSM_PLUGINS_LOG close failed: %v\n", err)
					}
				}()
				if bufPtr, ok := w.(*bytes.Buffer); ok {
					w = &teeWriter{buf: bufPtr, file: f}
				} else {
					w = io.MultiWriter(w, f)
				}
			}
		}

		log := func(format string, args ...any) {
			fmt.Fprintf(w, format, args...)
			if !strings.HasSuffix(format, "\n") {
				fmt.Fprintln(w)
			}
		}

		log("=== Update Plugins ===")
		log("")

		// Check disk space before starting downloads
		if err := CheckDiskSpaceForPluginUpdate(up.GameDir); err != nil {
			resultErr = fmt.Errorf("insufficient disk space for plugin update: %w", err)
			return resultErr
		}

		// Snapshot whatever is currently staged before it gets wiped below, so
		// "rollback to last working versions" has something to restore even if
		// the update we're about to attempt turns out to be broken.
		addonsDir := filepath.Join(up.GameDir, "csgo", "addons")
		if err := up.backupCurrentPlugins(w, addonsDir); err != nil {
			log("[WARN] Failed to snapshot current plugins before updating: %v", err)
			log("[WARN] Rolling back past this update will not be possible if it fails.")
		}

		// Ensure a clean plugin baseline before downloading new bundles so that
		// stale files from previous versions are not carried forward. The deploy
		// step will mirror this clean tree into each server's addons directory.
		if err := os.RemoveAll(addonsDir); err != nil && !os.IsNotExist(err) {
			resultErr = fmt.Errorf("failed to clean existing addons directory %s: %w", addonsDir, err)
			return resultErr
		}
		if err := os.MkdirAll(addonsDir, 0o755); err != nil {
			resultErr = err
			return resultErr
		}
		if err := os.MkdirAll(up.TempDir, 0o755); err != nil {
			resultErr = err
			return resultErr
		}

		// Ensure temp cleanup happens even on error
		defer func() {
			if err := os.RemoveAll(up.TempDir); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: Failed to cleanup temp directory %s: %v\n", up.TempDir, err)
			}
		}()

		var failed []string

		metamodVersion, err := up.downloadMetamod(w)
		if err != nil {
			log("[ERROR] Metamod:Source update failed: %v", err)
			failed = append(failed, "Metamod:Source")
		}
		cssVersion, err := up.downloadCounterStrikeSharp(w)
		if err != nil {
			log("[ERROR] CounterStrikeSharp update failed: %v", err)
			failed = append(failed, "CounterStrikeSharp")
		}
		matchzyVersion, err := up.downloadMatchZy(w)
		if err != nil {
			log("[ERROR] MatchZy update failed: %v", err)
			failed = append(failed, "MatchZy")
		}

		// WeaponPaints and its 3 required libraries are optional/best-effort:
		// they're for testing skins, not for hosting matches, so a failure here
		// (e.g. upstream renamed an asset) should warn rather than block the
		// Metamod/CSS/MatchZy update those failures already gate above.
		var optionalFailed []string
		weaponPaintsVersion, err := up.downloadWeaponPaints(w)
		if err != nil {
			log("[WARN] WeaponPaints update failed (non-fatal): %v", err)
			optionalFailed = append(optionalFailed, "WeaponPaints")
		}
		anyBaseLibVersion, err := up.downloadZipPlugin(w, "[AnyBaseLib]", "NickFox007/AnyBaseLibCS2", "AnyBaseLib")
		if err != nil {
			log("[WARN] AnyBaseLib update failed (non-fatal): %v", err)
			optionalFailed = append(optionalFailed, "AnyBaseLib")
		}
		playerSettingsVersion, err := up.downloadZipPlugin(w, "[PlayerSettings]", "NickFox007/PlayerSettingsCS2", "PlayerSettings")
		if err != nil {
			log("[WARN] PlayerSettings update failed (non-fatal): %v", err)
			optionalFailed = append(optionalFailed, "PlayerSettings")
		}
		menuManagerVersion, err := up.downloadZipPlugin(w, "[MenuManager]", "NickFox007/MenuManagerCS2", "MenuManager")
		if err != nil {
			log("[WARN] MenuManager update failed (non-fatal): %v", err)
			optionalFailed = append(optionalFailed, "MenuManager")
		}
		if len(optionalFailed) == 0 {
			up.copyWeaponPaintsGamedata(w)
		}

		if len(failed) == 0 {
			// Apply overrides to game_files/ for consistency (staging area)
			up.applyOverrides(w)
		}

		log("")
		if len(failed) == 0 {
			log("[✓] All plugins updated successfully!")
			log("")
			log("Installation summary:")
			log("  • Metamod:Source     → game_files/game/csgo/addons/metamod/")
			log("  • CounterStrikeSharp → game_files/game/csgo/addons/counterstrikesharp/")
			log("  • MatchZy            → game_files/game/csgo/addons/counterstrikesharp/plugins/MatchZy/")
			if len(optionalFailed) == 0 {
				log("  • WeaponPaints       → game_files/game/csgo/addons/counterstrikesharp/plugins/WeaponPaints/ (+ AnyBaseLib, PlayerSettings, MenuManager)")
			} else {
				log("  • WeaponPaints       → [!] partially failed: %s (see warnings above)", strings.Join(optionalFailed, ", "))
			}
			log("  • User overrides     → Applied to game_files/ and cs2-config/")

			manifest := pluginVersionManifest{
				Metamod:            metamodVersion,
				CounterStrikeSharp: cssVersion,
				MatchZy:            matchzyVersion,
				WeaponPaints:       weaponPaintsVersion,
				AnyBaseLib:         anyBaseLibVersion,
				PlayerSettings:     playerSettingsVersion,
				MenuManager:        menuManagerVersion,
				CapturedAt:         time.Now(),
			}
			if err := writeVersionManifest(up.versionManifestPath(), manifest); err != nil {
				log("[WARN] Failed to record installed plugin versions for future rollback: %v", err)
			}

			result = buf.String()
			return nil
		}

		log("[✗] Some plugins failed: %s", strings.Join(failed, ", "))
		result = buf.String()
		resultErr = fmt.Errorf("some plugins failed to update: %s", strings.Join(failed, ", "))
		return resultErr
	})

	if err != nil {
		return result, resultErr
	}
	return result, nil
}

// --- helpers ---

func (up *PluginUpdater) httpClient() *http.Client {
	return &http.Client{Timeout: TimeoutPluginDownload}
}

// downloadMetamod fetches and extracts the latest Metamod:Source build,
// returning its tag name (e.g. "2.0.0-git1466") for version tracking.
func (up *PluginUpdater) downloadMetamod(w io.Writer) (string, error) {
	const apiURL = "https://api.github.com/repos/alliedmodders/metamod-source/releases"

	fmt.Fprintln(w, "[Metamod] Fetching latest Metamod:Source prerelease...")
	var payload []metamodRelease
	if err := up.fetchJSON(apiURL, &payload); err != nil {
		return "", fmt.Errorf("failed to fetch Metamod releases from alliedmodders/metamod-source: %w", err)
	}

	release, ok := selectMetamodRelease(payload)
	if !ok {
		return "", fmt.Errorf("no Metamod releases found")
	}
	if !release.Prerelease {
		fmt.Fprintln(w, "[Metamod] No prerelease found; falling back to latest stable release.")
	}

	assetName, downloadURL := selectMetamodLinuxAsset(release.Assets)
	if downloadURL == "" {
		return "", fmt.Errorf("no suitable Metamod linux x86_64 asset found in release %s", release.TagName)
	}

	fmt.Fprintf(w, "[Metamod] Target: Metamod:Source %s (%s)\n", release.TagName, assetName)
	fmt.Fprintln(w, "[Metamod] Downloading Metamod:Source...")

	resp2, err := RetryHTTPGet(up.httpClient(), downloadURL, DefaultRetryConfig())
	if err != nil {
		return "", fmt.Errorf("failed to download Metamod archive from %s after retries: %w", downloadURL, err)
	}
	defer resp2.Body.Close()

	tmpPath := filepath.Join(up.TempDir, "metamod.tar.gz")
	f, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}

	pw := &downloadProgressWriter{
		dest:     f,
		progress: w,
		label:    "[Metamod]",
		total:    resp2.ContentLength,
	}
	written, err := io.Copy(pw, resp2.Body)
	if err != nil {
		_ = f.Close()
		return "", err
	}
	if written == 0 {
		_ = f.Close()
		return "", fmt.Errorf("downloaded Metamod archive from %s is empty (asset: %s)", downloadURL, assetName)
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	fmt.Fprintf(w, "[Metamod] Extracting to %s/csgo/...\n", up.GameDir)
	// Use system tar for simplicity; dependencies are installed by InstallDependencies.
	if err := runCmdLogged(w, "tar", "-xzf", tmpPath, "-C", filepath.Join(up.GameDir, "csgo")); err != nil {
		return "", err
	}
	return release.TagName, nil
}

func selectMetamodRelease(releases []metamodRelease) (metamodRelease, bool) {
	var latestPrerelease *metamodRelease
	var latestStable *metamodRelease
	for i := range releases {
		release := &releases[i]
		if release.Prerelease {
			if latestPrerelease == nil || metamodReleaseTime(*release).After(metamodReleaseTime(*latestPrerelease)) {
				latestPrerelease = release
			}
			continue
		}
		if latestStable == nil || metamodReleaseTime(*release).After(metamodReleaseTime(*latestStable)) {
			latestStable = release
		}
	}
	if latestPrerelease != nil {
		return *latestPrerelease, true
	}
	if latestStable != nil {
		return *latestStable, true
	}
	return metamodRelease{}, false
}

func metamodReleaseTime(release metamodRelease) time.Time {
	if release.PublishedAt != "" {
		if published, err := time.Parse(time.RFC3339, release.PublishedAt); err == nil {
			return published
		}
	}
	if release.CreatedAt != "" {
		if created, err := time.Parse(time.RFC3339, release.CreatedAt); err == nil {
			return created
		}
	}
	return time.Time{}
}

func selectMetamodLinuxAsset(assets []metamodReleaseAsset) (string, string) {
	type candidate struct {
		name string
		url  string
	}
	var fallback candidate
	for _, a := range assets {
		nameLower := strings.ToLower(a.Name)
		if !strings.Contains(nameLower, "linux") || !strings.HasSuffix(nameLower, ".tar.gz") {
			continue
		}
		if strings.Contains(nameLower, "x86_64") || strings.Contains(nameLower, "amd64") {
			return a.Name, a.URL
		}
		if fallback.url == "" {
			fallback = candidate{name: a.Name, url: a.URL}
		}
	}
	return fallback.name, fallback.url
}

// downloadCounterStrikeSharp fetches and extracts the latest CounterStrikeSharp
// release, returning its tag name (e.g. "v1.0.374") for version tracking.
func (up *PluginUpdater) downloadCounterStrikeSharp(w io.Writer) (string, error) {
	const apiURL = "https://api.github.com/repos/roflmuffin/CounterStrikeSharp/releases/latest"

	fmt.Fprintln(w, "[CSS] Fetching latest CounterStrikeSharp release...")
	var payload struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}

	if err := up.fetchJSON(apiURL, &payload); err != nil {
		return "", err
	}

	var downloadURL string
	for _, a := range payload.Assets {
		if strings.Contains(a.Name, "with-runtime-linux") {
			downloadURL = a.URL
			break
		}
	}
	if downloadURL == "" {
		for _, a := range payload.Assets {
			if strings.Contains(a.Name, "linux") {
				downloadURL = a.URL
				break
			}
		}
	}
	if downloadURL == "" {
		return "", fmt.Errorf("no suitable CounterStrikeSharp linux asset found")
	}

	fmt.Fprintf(w, "[CSS] Target: CounterStrikeSharp %s\n", payload.TagName)
	fmt.Fprintln(w, "[CSS] Downloading CounterStrikeSharp...")

	resp, err := RetryHTTPGet(up.httpClient(), downloadURL, DefaultRetryConfig())
	if err != nil {
		return "", fmt.Errorf("failed to download CounterStrikeSharp archive from %s after retries: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	tmpZip := filepath.Join(up.TempDir, "counterstrikesharp.zip")
	f, err := os.Create(tmpZip)
	if err != nil {
		return "", err
	}

	pw := &downloadProgressWriter{
		dest:     f,
		progress: w,
		label:    "[CSS]",
		total:    resp.ContentLength,
	}
	if _, err := io.Copy(pw, resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	fmt.Fprintf(w, "[CSS] Extracting to %s/csgo/...\n", up.GameDir)
	if err := up.unzipTo(tmpZip, filepath.Join(up.GameDir, "csgo")); err != nil {
		return "", err
	}
	return payload.TagName, nil
}

// downloadWeaponPaints fetches and extracts the latest WeaponPaints release
// (Nereziel/cs2-WeaponPaints), returning its tag name for version tracking.
// WeaponPaints' own zip is a simple "addons/counterstrikesharp/..." root like
// CounterStrikeSharp's, so this just wraps downloadZipPlugin with the right
// repo/asset — kept as its own named method (rather than only being called
// generically) since callers reference it directly.
func (up *PluginUpdater) downloadWeaponPaints(w io.Writer) (string, error) {
	return up.downloadZipPlugin(w, "[WeaponPaints]", "Nereziel/cs2-WeaponPaints", "WeaponPaints")
}

// downloadZipPlugin fetches the latest GitHub release of a simple CS2/CSS
// plugin whose release asset is a single zip with "addons/counterstrikesharp/..."
// at its root (same shape as CounterStrikeSharp's own release, unlike
// MatchZy's versioned-subdirectory zip), and extracts it into the staged
// game_files/csgo/ tree. assetSubstr is matched case-insensitively against
// release asset names to pick the right one when a release has extras (e.g.
// source zips, changelogs).
func (up *PluginUpdater) downloadZipPlugin(w io.Writer, label, repo, assetSubstr string) (string, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)

	fmt.Fprintf(w, "%s Fetching latest release from %s...\n", label, repo)
	var payload struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := up.fetchJSON(apiURL, &payload); err != nil {
		return "", fmt.Errorf("failed to fetch releases from %s: %w", repo, err)
	}

	var assetName, downloadURL string
	for _, a := range payload.Assets {
		if strings.Contains(strings.ToLower(a.Name), strings.ToLower(assetSubstr)) && strings.HasSuffix(strings.ToLower(a.Name), ".zip") {
			assetName, downloadURL = a.Name, a.URL
			break
		}
	}
	if downloadURL == "" {
		// Fall back to the only zip asset, if there's exactly one.
		for _, a := range payload.Assets {
			if strings.HasSuffix(strings.ToLower(a.Name), ".zip") {
				if downloadURL != "" {
					downloadURL = "" // more than one candidate; give up rather than guess
					break
				}
				assetName, downloadURL = a.Name, a.URL
			}
		}
	}
	if downloadURL == "" {
		return "", fmt.Errorf("no suitable zip asset found in %s release %s", repo, payload.TagName)
	}

	fmt.Fprintf(w, "%s Target: %s (%s)\n", label, payload.TagName, assetName)
	fmt.Fprintf(w, "%s Downloading...\n", label)

	resp, err := RetryHTTPGet(up.httpClient(), downloadURL, DefaultRetryConfig())
	if err != nil {
		return "", fmt.Errorf("failed to download %s archive from %s after retries: %w", repo, downloadURL, err)
	}
	defer resp.Body.Close()

	tmpZip := filepath.Join(up.TempDir, strings.ToLower(assetSubstr)+".zip")
	f, err := os.Create(tmpZip)
	if err != nil {
		return "", err
	}

	pw := &downloadProgressWriter{
		dest:     f,
		progress: w,
		label:    label,
		total:    resp.ContentLength,
	}
	if _, err := io.Copy(pw, resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	fmt.Fprintf(w, "%s Extracting to %s/csgo/...\n", label, up.GameDir)
	if err := up.unzipTo(tmpZip, filepath.Join(up.GameDir, "csgo")); err != nil {
		return "", err
	}
	return payload.TagName, nil
}

// copyWeaponPaintsGamedata copies WeaponPaints' bundled gamedata file from
// its plugin folder into CounterStrikeSharp's gamedata/ directory, per
// upstream's install instructions (CSS only auto-loads gamedata files placed
// directly under gamedata/, not from inside a plugin's own folder). Best
// effort: logs a warning rather than failing the whole update if the file
// isn't where expected (e.g. upstream restructures the zip).
func (up *PluginUpdater) copyWeaponPaintsGamedata(w io.Writer) {
	src := filepath.Join(up.GameDir, "csgo", "addons", "counterstrikesharp", "plugins", "WeaponPaints", "weaponpaints.json")
	data, err := os.ReadFile(src)
	if err != nil {
		fmt.Fprintf(w, "[WeaponPaints] [WARN] Could not find bundled gamedata at %s (skipping copy): %v\n", src, err)
		return
	}
	dstDir := filepath.Join(up.GameDir, "csgo", "addons", "counterstrikesharp", "gamedata")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		fmt.Fprintf(w, "[WeaponPaints] [WARN] Failed to create gamedata dir %s: %v\n", dstDir, err)
		return
	}
	dst := filepath.Join(dstDir, "weaponpaints.json")
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		fmt.Fprintf(w, "[WeaponPaints] [WARN] Failed to write %s: %v\n", dst, err)
		return
	}
	fmt.Fprintf(w, "[WeaponPaints] Copied gamedata to %s\n", dst)
}

// downloadMatchZy fetches and extracts the latest MatchZy Enhanced release,
// returning its tag name (e.g. "1.4.24") for version tracking.
func (up *PluginUpdater) downloadMatchZy(w io.Writer) (string, error) {
	fmt.Fprintln(w, "[MatchZy] Fetching latest MatchZy Enhanced release...")

	type release struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}

	var rel release
	if err := up.fetchJSON("https://api.github.com/repos/sivert-io/MatchZy-Enhanced/releases/latest", &rel); err != nil {
		return "", fmt.Errorf("failed to fetch MatchZy Enhanced releases from sivert-io/MatchZy-Enhanced: %w", err)
	}

	var downloadURL string
	for _, a := range rel.Assets {
		if strings.Contains(a.Name, "MatchZy") && !strings.Contains(a.Name, "with") {
			downloadURL = a.URL
			break
		}
	}
	if downloadURL == "" {
		for _, a := range rel.Assets {
			if strings.HasSuffix(a.Name, ".zip") {
				downloadURL = a.URL
				break
			}
		}
	}
	if downloadURL == "" {
		return "", fmt.Errorf("no suitable MatchZy asset found")
	}

	fmt.Fprintf(w, "[MatchZy] Target: MatchZy %s (Enhanced Fork)\n", rel.TagName)
	fmt.Fprintln(w, "[MatchZy] Downloading...")

	resp, err := RetryHTTPGet(up.httpClient(), downloadURL, DefaultRetryConfig())
	if err != nil {
		return "", fmt.Errorf("failed to download MatchZy archive from %s after retries: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	tmpZip := filepath.Join(up.TempDir, "matchzy.zip")
	f, err := os.Create(tmpZip)
	if err != nil {
		return "", err
	}

	pw := &downloadProgressWriter{
		dest:     f,
		progress: w,
		label:    "[MatchZy]",
		total:    resp.ContentLength,
	}
	if _, err := io.Copy(pw, resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	extractDir := filepath.Join(up.TempDir, "matchzy_extract")
	// Clean up extract directory if it exists from a previous failed attempt
	if err := os.RemoveAll(extractDir); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to clean extract directory %s: %w", extractDir, err)
	}
	// Ensure extract directory exists and is writable
	if err := EnsureDirectoryExists(extractDir); err != nil {
		return "", fmt.Errorf("failed to prepare extract directory: %w", err)
	}
	if err := up.unzipTo(tmpZip, extractDir); err != nil {
		return "", err
	}

	// Try to find a root containing addons/counterstrikesharp.
	matchzyRoot := ""
	_ = filepath.WalkDir(extractDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, "addons/counterstrikesharp") {
			matchzyRoot = filepath.Dir(filepath.Dir(path)) // up to csgo/
			return io.EOF                                  // early stop
		}
		return nil
	})
	if matchzyRoot == "" {
		// Fallback: look for any directory that contains MatchZy files
		// The zip might extract to a versioned subdirectory like MatchZy-1.4.10/
		entries, err := os.ReadDir(extractDir)
		if err == nil && len(entries) == 1 && entries[0].IsDir() {
			// Single subdirectory - likely the versioned folder
			matchzyRoot = filepath.Join(extractDir, entries[0].Name())
			// Check if this subdirectory has the structure we need
			if _, err := os.Stat(filepath.Join(matchzyRoot, "csgo", "addons")); err == nil {
				// Found csgo/addons structure, use this
			} else if _, err := os.Stat(filepath.Join(matchzyRoot, "addons")); err == nil {
				// Found addons at root, need to go up one level conceptually
				// But actually the structure might be matchzyRoot/csgo/addons or matchzyRoot/addons
				// Let's check for csgo first
				matchzyRoot = extractDir // Use extract dir and let rsync handle it
			} else {
				matchzyRoot = extractDir
			}
		} else {
			matchzyRoot = extractDir
		}
	}

	// Verify the source directory exists before rsync
	if fi, err := os.Stat(matchzyRoot); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("MatchZy extract directory not found or invalid: %s (error: %v)", matchzyRoot, err)
	}

	// Ensure destination exists - use absolute paths to avoid rsync getcwd() errors
	dstDir := filepath.Join(up.GameDir, "csgo")
	dstDirAbs, err := filepath.Abs(dstDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path for destination: %w", err)
	}

	if err := EnsureDirectoryExists(dstDirAbs); err != nil {
		return "", fmt.Errorf("failed to create destination directory %s: %w", dstDirAbs, err)
	}

	// Verify destination exists and is a directory
	if fi, err := os.Stat(dstDirAbs); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("destination directory does not exist or is not a directory: %s (error: %v)", dstDirAbs, err)
	}

	// Use absolute paths for rsync to avoid getcwd() errors
	matchzyRootAbs, err := filepath.Abs(matchzyRoot)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path for source: %w", err)
	}

	fmt.Fprintf(w, "[MatchZy] Syncing from %s to %s...\n", matchzyRootAbs, dstDirAbs)
	fmt.Fprintf(w, "[MatchZy] Root dir: %s, Game dir: %s\n", up.RootDir, up.GameDir)

	// Sync into game_files/game/csgo/ using absolute paths
	// Change to a safe directory before rsync to avoid getcwd() errors
	originalWd, _ := os.Getwd()
	defer func() {
		if originalWd != "" {
			_ = os.Chdir(originalWd)
		}
	}()

	// Change to /tmp (a safe, always-existing directory) before rsync
	if err := os.Chdir(os.TempDir()); err != nil {
		return "", fmt.Errorf("failed to change to temp directory: %w", err)
	}

	if err := runCmdLogged(w, "rsync", "-a", matchzyRootAbs+string(os.PathSeparator), dstDirAbs+string(os.PathSeparator)); err != nil {
		return "", fmt.Errorf("rsync failed: %w (source: %s, dest: %s, root: %s)", err, matchzyRootAbs, dstDirAbs, up.RootDir)
	}
	return rel.TagName, nil
}

func (up *PluginUpdater) applyOverrides(w io.Writer) {
	src := filepath.Join(up.OverridesDir, "csgo")
	if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
		return
	}
	fmt.Fprintln(w, "[Overrides] Applying custom config overrides from overrides/game/ ...")
	_ = runCmdLogged(w, "rsync", "-a", src+string(os.PathSeparator), filepath.Join(up.GameDir, "csgo")+string(os.PathSeparator))
}

// --- Plugin version tracking and rollback ---

// pluginVersionManifest records which plugin versions are staged in
// game_files/ at a point in time, so a later rollback can tell the user (and
// itself) what it is restoring.
type pluginVersionManifest struct {
	Metamod            string    `json:"metamod_version"`
	CounterStrikeSharp string    `json:"counterstrikesharp_version"`
	MatchZy            string    `json:"matchzy_version"`
	// WeaponPaints and its 3 required libraries are optional (skin testing,
	// not needed to host matches), so these may be empty even when the rest
	// of the manifest reflects a successful update.
	WeaponPaints   string    `json:"weaponpaints_version,omitempty"`
	AnyBaseLib     string    `json:"anybaselib_version,omitempty"`
	PlayerSettings string    `json:"playersettings_version,omitempty"`
	MenuManager    string    `json:"menumanager_version,omitempty"`
	CapturedAt     time.Time `json:"captured_at"`
}

// versionManifestPath is where CSM remembers which plugin versions are
// currently staged in game_files/. It lives outside game_files/ entirely so
// it's never touched by tar/zip extraction, rsync --delete, or overrides.
func (up *PluginUpdater) versionManifestPath() string {
	return filepath.Join(up.RootDir, "current-plugin-versions.json")
}

// pluginBackupsDir is where timestamped snapshots of the addons tree are
// kept, one taken right before each plugin update.
func (up *PluginUpdater) pluginBackupsDir() string {
	return filepath.Join(up.RootDir, PluginBackupsDirName)
}

func readVersionManifest(path string) (pluginVersionManifest, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pluginVersionManifest{}, false
	}
	var m pluginVersionManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return pluginVersionManifest{}, false
	}
	return m, true
}

func writeVersionManifest(path string, m pluginVersionManifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// backupCurrentPlugins snapshots the current addons tree (if any) into a
// timestamped directory under plugin_backups/ before it gets wiped by a new
// plugin update, pairing it with whatever version manifest was recorded for
// it. This is what makes "roll back to last working plugin versions"
// possible: the snapshot represents exactly what was running immediately
// before the update that follows.
func (up *PluginUpdater) backupCurrentPlugins(w io.Writer, addonsDir string) error {
	fi, err := os.Stat(addonsDir)
	if err != nil || !fi.IsDir() {
		return nil // nothing staged yet (first-ever install)
	}
	entries, err := os.ReadDir(addonsDir)
	if err != nil || len(entries) == 0 {
		return nil
	}

	backupsRoot := up.pluginBackupsDir()
	if err := os.MkdirAll(backupsRoot, 0o755); err != nil {
		return fmt.Errorf("failed to create plugin backups directory %s: %w", backupsRoot, err)
	}

	backupDir := filepath.Join(backupsRoot, time.Now().Format("20060102-150405"))
	if err := os.RemoveAll(backupDir); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return err
	}

	fmt.Fprintf(w, "[Backup] Snapshotting current plugins to %s before updating...\n", backupDir)
	if err := exec.Command("cp", "-a", addonsDir, filepath.Join(backupDir, "addons")).Run(); err != nil {
		return fmt.Errorf("failed to copy %s to backup: %w", addonsDir, err)
	}

	if manifest, ok := readVersionManifest(up.versionManifestPath()); ok {
		if err := writeVersionManifest(filepath.Join(backupDir, "manifest.json"), manifest); err != nil {
			fmt.Fprintf(w, "[Backup] [WARN] Failed to write manifest for backup: %v\n", err)
		}
	} else {
		fmt.Fprintln(w, "[Backup] [i] No version manifest found for the plugins being replaced; backup will be unlabeled.")
	}

	up.pruneOldPluginBackups(w)
	return nil
}

// pruneOldPluginBackups keeps only the MaxPluginBackups most recent snapshots
// under plugin_backups/, deleting older ones. Backup directory names are
// sortable timestamps (20060102-150405), so lexical order matches
// chronological order.
func (up *PluginUpdater) pruneOldPluginBackups(w io.Writer) {
	backupsRoot := up.pluginBackupsDir()
	entries, err := os.ReadDir(backupsRoot)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > MaxPluginBackups {
		oldest := names[0]
		names = names[1:]
		if err := os.RemoveAll(filepath.Join(backupsRoot, oldest)); err != nil {
			fmt.Fprintf(w, "[Backup] [WARN] Failed to prune old backup %s: %v\n", oldest, err)
		}
	}
}

// PluginBackup describes one snapshot under plugin_backups/.
type PluginBackup struct {
	ID          string // directory name / rollback id, e.g. "20260910-103337"
	Path        string
	Manifest    pluginVersionManifest
	HasManifest bool
}

// ListPluginBackups returns all available plugin snapshots, most recent
// first, so the TUI/CLI can show what a rollback would restore.
func ListPluginBackups() ([]PluginBackup, error) {
	return listPluginBackupsIn(NewPluginUpdater())
}

// ListPluginBackupsIn is ListPluginBackups against an explicit PluginUpdater,
// exported for tests that need an isolated RootDir instead of the process's
// real one.
func ListPluginBackupsIn(up *PluginUpdater) ([]PluginBackup, error) {
	return listPluginBackupsIn(up)
}

func listPluginBackupsIn(up *PluginUpdater) ([]PluginBackup, error) {
	backupsRoot := up.pluginBackupsDir()
	entries, err := os.ReadDir(backupsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var backups []PluginBackup
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(backupsRoot, e.Name())
		if fi, err := os.Stat(filepath.Join(dir, "addons")); err != nil || !fi.IsDir() {
			continue
		}
		manifest, hasManifest := readVersionManifest(filepath.Join(dir, "manifest.json"))
		backups = append(backups, PluginBackup{
			ID:          e.Name(),
			Path:        dir,
			Manifest:    manifest,
			HasManifest: hasManifest,
		})
	}

	sort.Slice(backups, func(i, j int) bool { return backups[i].ID > backups[j].ID })
	return backups, nil
}

// describeManifest renders a manifest as a short human-readable string for
// logs, falling back to "unknown" for any version that wasn't recorded.
func describeManifest(m pluginVersionManifest, hasManifest bool) string {
	if !hasManifest {
		return "versions unknown (taken before version tracking was added)"
	}
	orUnknown := func(v string) string {
		if v == "" {
			return "unknown"
		}
		return v
	}
	return fmt.Sprintf("Metamod %s, CounterStrikeSharp %s, MatchZy %s, WeaponPaints %s, captured %s",
		orUnknown(m.Metamod), orUnknown(m.CounterStrikeSharp), orUnknown(m.MatchZy), orUnknown(m.WeaponPaints),
		m.CapturedAt.Format(time.RFC1123))
}

// RollbackPlugins restores a previously backed-up addons snapshot into
// game_files/, so that a subsequent deploy pushes it out to every server.
// Pass an empty id (or "latest") to restore the most recent backup - i.e.
// the plugin versions that were running immediately before the last plugin
// update. This only restages game_files/; call DeployPluginsToServers (or
// RollbackAndDeployPluginsWithContext) afterwards to actually push it to
// servers and restart them.
//
// This function is protected by the same mutex as UpdatePlugins to prevent a
// concurrent update and rollback from racing on game_files/.
func RollbackPlugins(id string) (string, error) {
	var result string
	var resultErr error

	lockErr := withPluginUpdateLock(func() error {
		result, resultErr = rollbackPluginsIn(NewPluginUpdater(), id)
		return resultErr
	})
	if lockErr != nil {
		return result, lockErr
	}
	return result, resultErr
}

// rollbackPluginsIn is RollbackPlugins against an explicit PluginUpdater, run
// while the caller already holds pluginUpdateMutex. Split out so tests can
// exercise the restore logic against an isolated RootDir without going
// through NewPluginUpdater's real-system TmuxManager lookup.
func rollbackPluginsIn(up *PluginUpdater, id string) (string, error) {
	var buf bytes.Buffer
	var w io.Writer = &buf

	// Mirror logs into CSM_PLUGINS_LOG, same convention as UpdatePlugins,
	// so the TUI's existing plugin-log tail viewer works unchanged.
	if logPath := strings.TrimSpace(os.Getenv("CSM_PLUGINS_LOG")); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			defer func() {
				if err := f.Close(); err != nil {
					fmt.Fprintf(os.Stderr, "CSM_PLUGINS_LOG close failed: %v\n", err)
				}
			}()
			if bufPtr, ok := w.(*bytes.Buffer); ok {
				w = &teeWriter{buf: bufPtr, file: f}
			} else {
				w = io.MultiWriter(w, f)
			}
		}
	}

	log := func(format string, args ...any) {
		fmt.Fprintf(w, format, args...)
		if !strings.HasSuffix(format, "\n") {
			fmt.Fprintln(w)
		}
	}

	log("=== Rollback Plugins ===")
	log("")

	backups, err := listPluginBackupsIn(up)
	if err != nil {
		err = fmt.Errorf("failed to list plugin backups: %w", err)
		log("[ERROR] %v", err)
		return buf.String(), err
	}
	if len(backups) == 0 {
		err = fmt.Errorf("no plugin backups found under %s - a backup is taken automatically before each plugin update, so this only becomes available after at least one prior update", up.pluginBackupsDir())
		log("[ERROR] %v", err)
		return buf.String(), err
	}

	chosen := backups[0]
	if id != "" && !strings.EqualFold(id, "latest") {
		found := false
		for _, b := range backups {
			if b.ID == id {
				chosen = b
				found = true
				break
			}
		}
		if !found {
			err = fmt.Errorf("no plugin backup found with id %q", id)
			log("[ERROR] %v", err)
			return buf.String(), err
		}
	}

	log("Restoring plugin backup %s (%s)", chosen.ID, describeManifest(chosen.Manifest, chosen.HasManifest))
	log("")

	if err := CheckDiskSpaceForPluginUpdate(up.GameDir); err != nil {
		err = fmt.Errorf("insufficient disk space for plugin rollback: %w", err)
		log("[ERROR] %v", err)
		return buf.String(), err
	}

	addonsDir := filepath.Join(up.GameDir, "csgo", "addons")
	if err := os.RemoveAll(addonsDir); err != nil && !os.IsNotExist(err) {
		err = fmt.Errorf("failed to clean existing addons directory %s: %w", addonsDir, err)
		log("[ERROR] %v", err)
		return buf.String(), err
	}
	if err := os.MkdirAll(filepath.Dir(addonsDir), 0o755); err != nil {
		log("[ERROR] %v", err)
		return buf.String(), err
	}

	if err := exec.Command("cp", "-a", filepath.Join(chosen.Path, "addons"), addonsDir).Run(); err != nil {
		err = fmt.Errorf("failed to restore backup %s: %w", chosen.ID, err)
		log("[ERROR] %v", err)
		return buf.String(), err
	}

	if chosen.HasManifest {
		if err := writeVersionManifest(up.versionManifestPath(), chosen.Manifest); err != nil {
			log("[WARN] Failed to record restored plugin versions: %v", err)
		}
	} else {
		_ = os.Remove(up.versionManifestPath())
	}

	// Re-apply user overrides on top of the restored snapshot, in case they
	// were updated since that snapshot was taken.
	up.applyOverrides(w)

	log("[✓] Restored plugin backup %s into game_files/.", chosen.ID)
	log("Run the plugin deploy step to push this to all servers and restart them.")
	return buf.String(), nil
}

// downloadProgressWriter wraps a destination writer so that as bytes are
// written we can emit coarse-grained progress updates to a log writer. This is
// used for plugin downloads so both CLI and TUI flows can show live progress
// similar to wget/curl without overwhelming the logs.
type downloadProgressWriter struct {
	dest     io.Writer
	progress io.Writer
	label    string
	total    int64
	written  int64
	lastPct  int
}

func (pw *downloadProgressWriter) Write(p []byte) (int, error) {
	n, err := pw.dest.Write(p)
	if n <= 0 || pw.total <= 0 || pw.progress == nil {
		return n, err
	}

	pw.written += int64(n)
	pct := int(pw.written * 100 / pw.total)
	if pct > 100 {
		pct = 100
	}

	// Log on first write, every +5%, and at 100%.
	if pw.lastPct == 0 || pct >= pw.lastPct+5 || pct == 100 {
		pw.lastPct = pct
		mbTotal := float64(pw.total) / (1024.0 * 1024.0)
		mbWritten := float64(pw.written) / (1024.0 * 1024.0)
		if mbTotal > 0 {
			fmt.Fprintf(pw.progress, "%s Downloaded %d%% (%.1f / %.1f MB)\n", pw.label, pct, mbWritten, mbTotal)
		} else {
			fmt.Fprintf(pw.progress, "%s Downloaded %d%%\n", pw.label, pct)
		}
	}

	return n, err
}

func (up *PluginUpdater) fetchJSON(url string, v any) error {
	cfg := DefaultRetryConfig()
	data, err := RetryHTTPRead(up.httpClient(), url, cfg)
	if err != nil {
		return fmt.Errorf("failed to fetch JSON from %s after retries: %w", url, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("failed to parse JSON response from %s: %w", url, err)
	}
	return nil
}

func (up *PluginUpdater) unzipTo(zipPath, dest string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	for _, f := range r.File {
		fp := filepath.Join(dest, f.Name)
		if !strings.HasPrefix(fp, dest) {
			continue
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(fp, f.Mode()); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			return err
		}

		out, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
		if err != nil {
			_ = rc.Close()
			return err
		}

		if _, err := io.Copy(out, rc); err != nil {
			_ = out.Close()
			_ = rc.Close()
			return err
		}

		if err := out.Close(); err != nil {
			_ = rc.Close()
			return err
		}
		if err := rc.Close(); err != nil {
			return err
		}
	}
	return nil
}
