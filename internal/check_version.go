package internal

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const releasesLatestURL = "https://github.com/darknisfire/KakaoTalkAdBlock/releases/latest"

// curlExe is a variable so tests can point it at a missing binary.
var curlExe = curlPath()

// SystemDir returns the System32 directory; PATH is never searched.
func SystemDir() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32")
}

// curlPath returns the curl.exe bundled with Windows.
func curlPath() string {
	return filepath.Join(SystemDir(), "curl.exe")
}

// CheckLatestVersion resolves GitHub's /releases/latest redirect without pulling
// encoding/json or net/http into the binary, and without consuming REST API quota.
func CheckLatestVersion(ctx context.Context, currentVersion string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, curlExe,
		"-q", "-s", "-f", "-o", os.DevNull,
		"-w", "%{redirect_url}", "-m", "10",
		"-A", "KakaoTalkAdBlock/"+currentVersion,
		releasesLatestURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		return currentVersion, false
	}

	tagName, ok := parseLatestTagFromRedirect(string(out))
	if !ok {
		return currentVersion, false
	}

	if hasNewRelease(currentVersion, tagName) {
		return tagName, true
	}

	return currentVersion, false
}

// parseLatestTagFromRedirect extracts the release tag from a GitHub
// .../releases/tag/<tag> redirect URL.
func parseLatestTagFromRedirect(redirectURL string) (string, bool) {
	const marker = "/releases/tag/"
	s := strings.TrimSpace(redirectURL)
	idx := strings.Index(s, marker)
	if idx < 0 {
		return "", false
	}
	tag := s[idx+len(marker):]
	if i := strings.IndexAny(tag, "?#"); i >= 0 {
		tag = tag[:i]
	}
	tag = strings.TrimSuffix(tag, "/")
	tag = strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V")
	if tag == "" || strings.Contains(tag, "/") {
		return "", false
	}
	return tag, true
}

func hasNewRelease(current, latest string) bool {
	v1Parts := strings.Split(current, ".")
	v2Parts := strings.Split(latest, ".")

	for i := 0; i < len(v1Parts) && i < len(v2Parts); i++ {
		v1Part, err := strconv.Atoi(v1Parts[i])
		if err != nil {
			return false
		}
		v2Part, err := strconv.Atoi(v2Parts[i])
		if err != nil {
			return false
		}

		if v1Part > v2Part {
			return false
		} else if v1Part < v2Part {
			return true
		}
	}
	return false
}
