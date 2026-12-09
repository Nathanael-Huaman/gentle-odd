package design

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// IsLoopbackBrowserURL reports whether raw is a valid http or https URL
// targeting a loopback host (127.0.0.1, localhost, or [::1]) without
// credentials, whitespace, or control characters.
func IsLoopbackBrowserURL(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b == 0x7f {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "127.0.0.1", "localhost":
		return true
	case "::1":
		return strings.HasPrefix(u.Host, "[::1]")
	default:
		return false
	}
}

func browserOpenerCommand(goos, rawURL string, getenv func(string) string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "/usr/bin/open", []string{rawURL}, nil
	case "linux":
		return "xdg-open", []string{rawURL}, nil
	case "windows":
		sysRoot := getenv("SystemRoot")
		if sysRoot == "" {
			sysRoot = getenv("SYSTEMROOT")
		}
		if sysRoot == "" || !filepath.IsAbs(sysRoot) {
			return "", nil, errors.New("SystemRoot is not set to an absolute path")
		}
		return filepath.Join(sysRoot, "System32", "rundll32.exe"), []string{"url.dll,FileProtocolHandler", rawURL}, nil
	default:
		return "", nil, fmt.Errorf("unsupported operating system %q for browser launch", goos)
	}
}

// OpenBrowser launches rawURL in the user's default browser without shell
// interpolation. Only loopback http/https URLs are accepted. When
// GENTLE_DESIGN_OPEN_BROWSER=0 is set, it skips launching and returns (false, nil).
func OpenBrowser(rawURL string) (bool, error) {
	return openBrowserWith(rawURL, runtime.GOOS, os.Getenv, func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() {
			_ = cmd.Wait()
		}()
		return nil
	})
}

func openBrowserWith(
	rawURL string,
	goos string,
	getenv func(string) string,
	start func(name string, args ...string) error,
) (bool, error) {
	if !IsLoopbackBrowserURL(rawURL) {
		return false, errors.New("only loopback http/https URLs can be opened")
	}
	if getenv("GENTLE_DESIGN_OPEN_BROWSER") == "0" {
		return false, nil
	}
	bin, args, err := browserOpenerCommand(goos, rawURL, getenv)
	if err != nil {
		return false, err
	}
	if err := start(bin, args...); err != nil {
		return false, err
	}
	return true, nil
}
