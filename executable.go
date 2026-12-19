package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// piExtraSearchDirs: where pi lands when installed outside Vantaloom (the usual user bins; npm / bun / Homebrew and the
// other package managers are searched by adapterkit). The release tarballs unpack into a `pi/` folder, so every search
// folder is also looked into one level down (Spec.BinarySubdirs).
func piExtraSearchDirs() []string {
	home, _ := os.UserHomeDir()
	return piExtraSearchDirsFor(runtime.GOOS, home, os.Getenv("APPDATA"))
}

func piExtraSearchDirsFor(goos, home, appData string) []string {
	var dirs []string
	if strings.TrimSpace(home) != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".bun", "bin"),
		)
	}
	switch goos {
	case "windows":
		if strings.TrimSpace(appData) != "" {
			dirs = append(dirs, filepath.Join(appData, "npm"))
		}
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	default:
		dirs = append(dirs, "/usr/local/bin")
	}
	return dirs
}
