package csm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// weaponPaintsPluginDirs are the CounterStrikeSharp plugin folders that make
// up the WeaponPaints bundle: the plugin itself plus the 3 libraries it
// requires (see Nereziel/cs2-WeaponPaints's README: AnyBaseLibCS2,
// PlayerSettingsCS2, MenuManagerCS2). They're toggled together as one unit
// since WeaponPaints doesn't function without them and nothing else on this
// fleet currently depends on them.
var weaponPaintsPluginDirs = []string{"WeaponPaints", "AnyBaseLib", "PlayerSettings", "MenuManager"}

// weaponPaintsMarkerFile returns the path to the per-server marker file whose
// presence means WeaponPaints is enabled on that server. It deliberately
// lives outside game/csgo/addons/ (a sibling of the server's game/ dir) so it
// survives the `rsync -a --delete` that DeployPluginsToServers runs against
// that tree on every plugin update/deploy - see the reconciliation call in
// update.go's per-server deploy loop.
func weaponPaintsMarkerFile(user string, server int) string {
	return filepath.Join("/home", user, fmt.Sprintf("server-%d", server), "weaponpaints.enabled")
}

// WeaponPaintsServerState is one server's WeaponPaints on/off state, as
// reported by WeaponPaintsStatus.
type WeaponPaintsServerState struct {
	Server  int  `json:"server"`
	Enabled bool `json:"enabled"`
}

// WeaponPaintsStatus reports the current enabled/disabled state for every
// known server, driven purely by marker-file presence. Safe to call as the
// CS2 service user (no root required) - it only reads files.
func WeaponPaintsStatus() ([]WeaponPaintsServerState, error) {
	mgr, err := NewTmuxManager()
	if err != nil {
		return nil, err
	}
	var states []WeaponPaintsServerState
	for i := 1; i <= mgr.NumServers; i++ {
		_, statErr := os.Stat(weaponPaintsMarkerFile(mgr.CS2User, i))
		states = append(states, WeaponPaintsServerState{Server: i, Enabled: statErr == nil})
	}
	return states, nil
}

// WeaponPaintsEnable turns WeaponPaints (and its dependency plugins) on for
// one server and restarts just that server.
func WeaponPaintsEnable(server int) (string, error) {
	return setWeaponPaintsEnabled(server, true)
}

// WeaponPaintsDisable is the inverse of WeaponPaintsEnable.
func WeaponPaintsDisable(server int) (string, error) {
	return setWeaponPaintsEnabled(server, false)
}

// setWeaponPaintsEnabled is the shared implementation behind
// WeaponPaintsEnable/Disable. Unlike RollbackPlugins, this never touches the
// root-owned /opt/cs2-server-manager tree - only files under this one
// server's own /home/<user>/server-N/ directory - so it's safe to call
// directly as the CS2 service user over SSH, with no sudoers rule needed.
func setWeaponPaintsEnabled(server int, enabled bool) (string, error) {
	var buf bytes.Buffer
	log := func(format string, args ...any) {
		fmt.Fprintf(&buf, format, args...)
		if !strings.HasSuffix(format, "\n") {
			fmt.Fprintln(&buf)
		}
	}

	mgr, err := NewTmuxManager()
	if err != nil {
		return buf.String(), err
	}
	if server < 1 || server > mgr.NumServers {
		return buf.String(), fmt.Errorf("server %d not found (this host has %d server(s))", server, mgr.NumServers)
	}

	pluginsDir := filepath.Join(mgr.serverDir(server), "game", "csgo", "addons", "counterstrikesharp", "plugins")
	marker := weaponPaintsMarkerFile(mgr.CS2User, server)

	if err := applyWeaponPaintsFolderState(log, pluginsDir, enabled); err != nil {
		return buf.String(), err
	}

	if enabled {
		if err := os.WriteFile(marker, []byte("1\n"), 0o644); err != nil {
			return buf.String(), fmt.Errorf("failed to write marker file %s: %w", marker, err)
		}
		if err := ensureFollowGuidelinesDisabled(log, mgr.serverDir(server)); err != nil {
			log("  [!] Failed to update core.json FollowCS2ServerGuidelines for server-%d: %v", server, err)
		}
		log("[✓] WeaponPaints enabled for server-%d", server)
	} else {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return buf.String(), fmt.Errorf("failed to remove marker file %s: %w", marker, err)
		}
		log("[✓] WeaponPaints disabled for server-%d", server)
	}

	log("Restarting server-%d...", server)
	if err := mgr.Restart(server); err != nil {
		return buf.String(), fmt.Errorf("WeaponPaints state updated but restarting server-%d failed: %w", server, err)
	}
	log("[✓] server-%d restarted", server)

	return buf.String(), nil
}

// applyWeaponPaintsFolderState renames each WeaponPaints bundle folder
// between its enabled name (e.g. "WeaponPaints", loaded by CounterStrikeSharp)
// and disabled name (e.g. "WeaponPaints.disabled", skipped - CSS only loads a
// plugin whose folder name matches its .dll name). Idempotent: a folder
// that's already in the target state, or not staged on this server at all
// (e.g. before the first `csm update-plugins` deploy), is left alone.
func applyWeaponPaintsFolderState(log func(string, ...any), pluginsDir string, enabled bool) error {
	for _, name := range weaponPaintsPluginDirs {
		enabledPath := filepath.Join(pluginsDir, name)
		disabledPath := filepath.Join(pluginsDir, name+".disabled")

		if enabled {
			if _, err := os.Stat(disabledPath); err == nil {
				if err := os.Rename(disabledPath, enabledPath); err != nil {
					return fmt.Errorf("failed to enable %s: %w", name, err)
				}
				log("  [*] %s -> enabled", name)
			} else if _, err := os.Stat(enabledPath); err != nil {
				log("  [i] %s is not staged on this server yet (run `csm update-plugins` + deploy first)", name)
			}
		} else if _, err := os.Stat(enabledPath); err == nil {
			if err := os.Rename(enabledPath, disabledPath); err != nil {
				return fmt.Errorf("failed to disable %s: %w", name, err)
			}
			log("  [*] %s -> disabled", name)
		}
	}
	return nil
}

// ensureFollowGuidelinesDisabled sets FollowCS2ServerGuidelines=false in a
// server's CounterStrikeSharp core.json, which upstream WeaponPaints docs say
// is required for skins to actually render. Edits the file as a generic
// key/value map so every other setting an admin has configured is preserved.
func ensureFollowGuidelinesDisabled(log func(string, ...any), serverDir string) error {
	corePath := filepath.Join(serverDir, "game", "csgo", "addons", "counterstrikesharp", "configs", "core.json")
	data, err := os.ReadFile(corePath)
	if err != nil {
		return fmt.Errorf("core.json not found at %s: %w", corePath, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("core.json is not valid JSON: %w", err)
	}
	if v, ok := cfg["FollowCS2ServerGuidelines"].(bool); ok && !v {
		return nil // already disabled
	}
	cfg["FollowCS2ServerGuidelines"] = false
	out, err := json.MarshalIndent(cfg, "", "    ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(corePath, out, 0o644); err != nil {
		return err
	}
	log("  [*] Set FollowCS2ServerGuidelines=false in core.json (required by WeaponPaints for skins to render)")
	return nil
}

// weaponPaintsDBConfig mirrors the JSON shape WeaponPaints itself expects at
// addons/counterstrikesharp/configs/plugins/WeaponPaints/WeaponPaints.json -
// field names are dictated by the plugin, not CSM's own convention.
type weaponPaintsDBConfig struct {
	DatabaseHost     string `json:"DatabaseHost"`
	DatabasePort     int    `json:"DatabasePort"`
	DatabaseUser     string `json:"DatabaseUser"`
	DatabasePassword string `json:"DatabasePassword"`
	DatabaseName     string `json:"DatabaseName"`
}

// SetupWeaponPaintsDB provisions a `weaponpaints` database + user inside the
// existing matchzy-mysql Docker container - WeaponPaints is an opt-in
// skin-testing plugin, not worth standing up a second MySQL container for -
// and writes WeaponPaints' own config file into the shared overrides tree so
// it survives plugin redeploys, the same way MatchZy's database.json does
// (see setupMatchZyDatabaseGo in bootstrap.go).
func SetupWeaponPaintsDB() (string, error) {
	var buf bytes.Buffer
	log := func(format string, args ...any) {
		fmt.Fprintf(&buf, format, args...)
		if !strings.HasSuffix(format, "\n") {
			fmt.Fprintln(&buf)
		}
	}

	cs2User := getenvDefault("CS2_USER", DefaultCS2User)
	containerName := getenvDefault("MATCHZY_DB_CONTAINER", DefaultMatchzyContainerName)
	rootPass := getenvDefault("MATCHZY_DB_ROOT_PASSWORD", DefaultMatchzyRootPassword)
	dbName := getenvDefault("WEAPONPAINTS_DB_NAME", DefaultWeaponPaintsDBName)
	dbUser := getenvDefault("WEAPONPAINTS_DB_USER", DefaultWeaponPaintsDBUser)
	dbPass := getenvDefault("WEAPONPAINTS_DB_PASSWORD", DefaultWeaponPaintsDBPassword)

	if out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", containerName).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
		return buf.String(), fmt.Errorf("MySQL container %q is not running - set up the MatchZy database first (it provisions this container): %v", containerName, err)
	}
	log("[*] Provisioning WeaponPaints database %q on existing container %q...", dbName, containerName)

	sql := fmt.Sprintf(
		"CREATE DATABASE IF NOT EXISTS `%s`; "+
			"CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'; "+
			"GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'%%'; "+
			"FLUSH PRIVILEGES;",
		dbName, dbUser, dbPass, dbName, dbUser,
	)
	cmd := exec.Command("docker", "exec", containerName, "mysql", "-uroot", "-p"+rootPass, "-e", sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		return buf.String(), fmt.Errorf("failed to provision WeaponPaints database: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	log("  [✓] Database %q and user %q ready", dbName, dbUser)

	cfgPath := filepath.Join("/home", cs2User, "overrides", "game", "csgo", "addons", "counterstrikesharp", "configs", "plugins", "WeaponPaints", "WeaponPaints.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return buf.String(), err
	}
	dbCfg := weaponPaintsDBConfig{
		DatabaseHost:     "127.0.0.1",
		DatabasePort:     3306,
		DatabaseUser:     dbUser,
		DatabasePassword: dbPass,
		DatabaseName:     dbName,
	}
	data, err := json.MarshalIndent(dbCfg, "", "  ")
	if err != nil {
		return buf.String(), err
	}
	if err := os.WriteFile(cfgPath, data, 0o664); err != nil {
		return buf.String(), err
	}
	if os.Geteuid() == 0 {
		_ = ensureOwnedByUser(cs2User, filepath.Dir(cfgPath))
		_ = ensureOwnedByUser(cs2User, cfgPath)
	}
	log("  [✓] Wrote %s", cfgPath)
	log("[i] This overrides-tree file is synced into every server's addons/ on the next `csm update-plugins` deploy (same as MatchZy's database.json).")

	return buf.String(), nil
}
