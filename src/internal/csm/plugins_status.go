package csm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PluginStatus is one plugin's install/enabled state and staged version, for
// a single server (see PluginsStatus).
type PluginStatus struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	// Version is the version currently staged in game_files/ (from the
	// version manifest UpdatePlugins writes), not necessarily what this
	// specific server is running if a deploy hasn't happened since. Empty
	// when unknown (e.g. no update has been run yet, or this plugin is
	// optional and its last update failed - see UpdatePlugins).
	Version string `json:"version,omitempty"`
}

// ServerPluginsStatus is PluginStatus for every plugin csm manages, on one
// server.
type ServerPluginsStatus struct {
	Server  int            `json:"server"`
	Plugins []PluginStatus `json:"plugins"`
}

// PluginsStatus reports the install/enabled state and staged version of
// every plugin csm manages for one server: Metamod:Source,
// CounterStrikeSharp, MatchZy, and the WeaponPaints bundle (reported as a
// single unit, same as the enable/disable toggle treats it - see
// weaponPaintsPluginDirs). Read-only and safe to call as the CS2 service
// user, no root required.
func PluginsStatus(server int) (ServerPluginsStatus, error) {
	mgr, err := NewTmuxManager()
	if err != nil {
		return ServerPluginsStatus{}, err
	}
	if server < 1 || server > mgr.NumServers {
		return ServerPluginsStatus{}, fmt.Errorf("server %d not found (this host has %d server(s))", server, mgr.NumServers)
	}

	up := NewPluginUpdater()
	manifest, _ := readVersionManifest(up.versionManifestPath())

	gameCsgo := filepath.Join(mgr.serverDir(server), "game", "csgo")
	addonsDir := filepath.Join(gameCsgo, "addons")
	pluginsDir := filepath.Join(addonsDir, "counterstrikesharp", "plugins")

	metamodInstalled := dirExists(filepath.Join(addonsDir, "metamod"))
	metamodEnabled := metamodInstalled && gameinfoHasMetamod(filepath.Join(gameCsgo, "gameinfo.gi"))

	// CounterStrikeSharp itself has no separate on/off toggle in csm - it's
	// "enabled" whenever it's installed and Metamod (which loads it) is too.
	cssInstalled := dirExists(filepath.Join(addonsDir, "counterstrikesharp", "api")) ||
		dirExists(filepath.Join(addonsDir, "counterstrikesharp", "dotnet"))
	cssEnabled := cssInstalled && metamodEnabled

	// Likewise MatchZy: no on/off toggle of its own, just present-or-not.
	matchzyInstalled := dirExists(filepath.Join(pluginsDir, "MatchZy"))
	matchzyEnabled := matchzyInstalled && cssEnabled

	wpInstalled, wpEnabledFolder := pluginFolderInstalledEnabled(pluginsDir, weaponPaintsPluginDirs[0])
	weaponPaintsEnabled := wpInstalled && wpEnabledFolder && cssEnabled

	plugins := []PluginStatus{
		{Name: "Metamod:Source", Installed: metamodInstalled, Enabled: metamodEnabled, Version: manifest.Metamod},
		{Name: "CounterStrikeSharp", Installed: cssInstalled, Enabled: cssEnabled, Version: manifest.CounterStrikeSharp},
		{Name: "MatchZy", Installed: matchzyInstalled, Enabled: matchzyEnabled, Version: manifest.MatchZy},
		{Name: "WeaponPaints", Installed: wpInstalled, Enabled: weaponPaintsEnabled, Version: manifest.WeaponPaints},
	}

	return ServerPluginsStatus{Server: server, Plugins: plugins}, nil
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func gameinfoHasMetamod(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "csgo/addons/metamod")
}

// pluginFolderInstalledEnabled reports whether a CounterStrikeSharp plugin
// folder is staged on this server at all, and if so, whether it's in its
// enabled (loaded) or ".disabled" (skipped) form - see
// applyWeaponPaintsFolderState for the convention this reads.
func pluginFolderInstalledEnabled(pluginsDir, name string) (installed, enabled bool) {
	if dirExists(filepath.Join(pluginsDir, name)) {
		return true, true
	}
	if dirExists(filepath.Join(pluginsDir, name+".disabled")) {
		return true, false
	}
	return false, false
}
