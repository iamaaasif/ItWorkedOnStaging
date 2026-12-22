package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const nodeDist = "https://nodejs.org/dist/"

// ensureNode returns the folder of an installed Node major version, installing
// the newest release of it on first use. Versions sit side by side.
func (a *Agent) ensureNode(ctx context.Context, major string, line func(string)) (string, error) {
	a.nodeMu.Lock()
	defer a.nodeMu.Unlock()
	dir := filepath.Join(a.NodeDir, major)
	if _, err := os.Stat(filepath.Join(dir, "bin/node")); err == nil {
		return dir, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	body, err := httpGet(ctx, nodeDist+"index.json")
	if err != nil {
		return "", fmt.Errorf("couldn't reach nodejs.org: %w", err)
	}
	var index []struct{ Version string }
	err = json.NewDecoder(body).Decode(&index)
	body.Close()
	if err != nil {
		return "", err
	}
	version := ""
	for _, v := range index { // newest first
		if strings.HasPrefix(v.Version, "v"+major+".") {
			version = v.Version
			break
		}
	}
	if version == "" {
		return "", fmt.Errorf("nodejs.org has no Node %s", major)
	}
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if arch == "" {
		return "", errors.New("no Node build for " + runtime.GOARCH)
	}
	line("Installing Node " + version)
	name := fmt.Sprintf("node-%s-linux-%s.tar.xz", version, arch)

	sums, err := httpGet(ctx, nodeDist+version+"/SHASUMS256.txt")
	if err != nil {
		return "", err
	}
	want := ""
	for sc := bufio.NewScanner(sums); sc.Scan(); {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[1] == name {
			want = f[0]
		}
	}
	sums.Close()
	if want == "" {
		return "", errors.New("no checksum published for " + name)
	}

	if err := os.MkdirAll(a.NodeDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(a.NodeDir, ".install-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	f, err := os.Create(filepath.Join(tmp, "node.tar.xz"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	tar, err := httpGet(ctx, nodeDist+version+"/"+name)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), tar)
	tar.Close()
	if err != nil {
		return "", err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return "", errors.New("the Node download doesn't match its published checksum")
	}
	out := filepath.Join(tmp, "node")
	if err := os.Mkdir(out, 0o755); err != nil {
		return "", err
	}
	if _, err := run(ctx, "tar", "-xJf", f.Name(), "-C", out, "--strip-components=1", "--no-same-owner"); err != nil {
		return "", err
	}
	return dir, os.Rename(out, dir)
}

func httpGet(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "iwos-agent")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("%s answered %s", url, res.Status)
	}
	return res.Body, nil
}
