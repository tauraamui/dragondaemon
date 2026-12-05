package reolink

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvPath is where a camera's credentials live by default:
// ~/.config/cctv/<camera>.env.
func EnvPath(camera string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "cctv", camera+".env")
}

// LoadEnv reads <PREFIX>_HOST, _USER and _PASS from an env file.
func LoadEnv(path string) (host, user, pass string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch {
		case strings.HasSuffix(k, "_HOST"):
			host = v
		case strings.HasSuffix(k, "_USER"):
			user = v
		case strings.HasSuffix(k, "_PASS"):
			pass = v
		}
	}
	if host == "" || user == "" {
		return "", "", "", fmt.Errorf("%s: need *_HOST and *_USER", path)
	}
	return host, user, pass, sc.Err()
}
