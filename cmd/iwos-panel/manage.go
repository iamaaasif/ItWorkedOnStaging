package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// releaseKey is set when a release is built: updates have to be signed with it.
var releaseKey string

const (
	repo      = "iamaaasif/ItWorkedOnStaging"
	tokenFile = "/etc/iwos-panel/github-token"
	backupDir = "/var/backups/iwos-panel"
)

// --- backups of the panel itself

func runBackup(args []string) error {
	if err := needRoot(); err != nil {
		return err
	}
	file := ""
	if len(args) > 0 {
		file = args[0]
	}
	file, err := backup(file)
	if err != nil {
		return err
	}
	fmt.Println("Saved in " + file + ".\nIt opens everything the panel can reach, so keep it as safe as a password.")
	return nil
}

func backup(file string) (string, error) {
	if file == "" {
		file = filepath.Join(backupDir, "panel-"+time.Now().UTC().Format("20060102-150405")+".tar.gz")
	}
	file, err := filepath.Abs(file)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return "", errors.New("the panel has no data yet")
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if active() { // so the database is at rest
		if err := systemctl("stop", service); err != nil {
			return "", err
		}
		defer func() {
			err := systemctl("start", service)
			if b, e := os.ReadFile(confFile); err == nil && e == nil {
				err = waitUp(readConf(b), time.Minute)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	}
	cmd := exec.Command("tar", "-cz", "--exclude=./restic-cache", "--transform=s,^\\./,data/,;s,^\\.$,data,;s,^iwos-panel$,settings,", "-C", real, ".", "-C", filepath.Dir(confFile), filepath.Base(confFile))
	cmd.Stdout, cmd.Stderr = f, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Remove(file)
		return "", fmt.Errorf("tar: %w", err)
	}
	return file, f.Sync()
}

func runRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "don't ask")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		return errors.New("usage: iwos-panel restore FILE")
	}
	if err := needRoot(); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("/var/lib", ".iwos-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if out, err := exec.Command("tar", "-xz", "--no-same-owner", "-C", tmp, "-f", fs.Arg(0)).CombinedOutput(); err != nil {
		return fmt.Errorf("that file can't be read: %s", strings.TrimSpace(string(out)))
	}
	for _, n := range []string{"data/panel.db", "data/master.key", "data/pki", "settings"} {
		if _, err := os.Lstat(filepath.Join(tmp, n)); err != nil {
			return errors.New("that isn't a backup of the panel: " + n + " is missing")
		}
	}
	_, err = os.Stat(filepath.Join(dataDir, "panel.db"))
	if err == nil && !*yes {
		fmt.Print("This replaces everything the panel on this server knows now. The current data is backed up first.\nType RESTORE to go on: ")
		if s, _ := bufio.NewReader(os.Stdin).ReadString('\n'); strings.TrimSpace(s) != "RESTORE" {
			return errors.New("nothing was changed")
		}
	}
	if err == nil {
		saved, err := backup("")
		if err != nil {
			return fmt.Errorf("the current data couldn't be backed up, so nothing was changed: %w", err)
		}
		fmt.Println("The data from before is in " + saved)
	}
	if err := systemctl("stop", service); err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		real = dataDir
	}
	if err := os.RemoveAll(real); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(tmp, "data"), real); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(tmp, "settings"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(confFile, b, 0o600); err != nil {
		return err
	}
	_ = os.Chown(real, 0, 0) // systemd hands it to the service's user
	if err := systemctl("enable", service); err != nil {
		return err
	}
	if err := systemctl("restart", service); err != nil {
		return err
	}
	c := readConf(b)
	if err := waitUp(c, 90*time.Second); err != nil {
		return err
	}
	fmt.Println("Restored, and the panel is up.")
	return tellOpen(c)
}

// --- updates, from the releases on GitHub

type release struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"assets"`
}

// github fetches something from the repository. A public one needs no token.
func github(ctx context.Context, url, accept string, w io.Writer) error {
	b, err := os.ReadFile(tokenFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tok := strings.TrimSpace(string(b))
	get := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		req.Header.Set("User-Agent", "iwos-panel")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok) // not passed on to another host
		}
		return http.DefaultClient.Do(req)
	}
	res, err := get(tok)
	if err == nil && tok != "" && res.StatusCode == 401 { // an expired token is worse than none
		res.Body.Close()
		res, err = get("")
	}
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
	case 404:
		return errors.New("GitHub shows no release of " + repo + ". Either nothing is released yet, or the repository is private. Then run: sudo iwos-panel token")
	case 403, 429:
		return errors.New("GitHub doesn't answer more requests from this address for now. Try again in an hour")
	default:
		return errors.New("GitHub says " + res.Status)
	}
	_, err = io.Copy(w, io.LimitReader(res.Body, 500<<20))
	return err
}

var tagName = regexp.MustCompile(`^v[0-9]+(\.[0-9]+){1,3}$`)

func newer(a, b string) bool {
	return exec.Command("dpkg", "--compare-versions", a, "gt", b).Run() == nil
}

func runUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	check := fs.Bool("check", false, "only say whether there is a newer version")
	file := fs.String("file", "", "a package you downloaded; its .sig file has to be next to it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := needRoot(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	deb := *file
	if deb == "" {
		var text strings.Builder
		if err := github(ctx, env("IWOS_GITHUB_API", "https://api.github.com")+"/repos/"+repo+"/releases/latest", "application/vnd.github+json", &text); err != nil {
			return err
		}
		var r release
		if err := json.Unmarshal([]byte(text.String()), &r); err != nil {
			return err
		}
		if !tagName.MatchString(r.Tag) {
			return errors.New("the latest release has an odd name: " + r.Tag)
		}
		if !newer(r.Tag[1:], version) {
			fmt.Println("Up to date, version " + version + ".")
			return nil
		}
		fmt.Println("Version " + r.Tag[1:] + " is out; this is " + version + ".")
		if *check {
			return nil
		}
		dir, err := os.MkdirTemp("", "iwos-update-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		_ = os.Chmod(dir, 0o755) // apt reads it as another user
		name := "iwos-panel_" + r.Tag[1:] + "_" + runtime.GOARCH + ".deb"
		deb = filepath.Join(dir, name)
		for _, want := range []string{name, name + ".sig"} {
			url := ""
			for _, a := range r.Assets {
				if a.Name == want {
					url = a.URL
				}
			}
			if url == "" {
				return errors.New("the release has no " + want)
			}
			f, err := os.Create(filepath.Join(dir, want))
			if err != nil {
				return err
			}
			if err := errors.Join(github(ctx, url, "application/octet-stream", f), f.Close()); err != nil {
				return err
			}
		}
	}
	next, err := checkPackage(deb, releaseKey)
	if err != nil {
		return err
	}
	if !newer(next, version) {
		return errors.New("that package is version " + next + ", which isn't newer than " + version)
	}
	if deb, err = filepath.Abs(deb); err != nil {
		return err
	}
	if _, err := os.Stat(dataDir); err == nil {
		saved, err := backup("")
		if err != nil {
			return fmt.Errorf("the panel's data couldn't be backed up, so nothing was updated: %w", err)
		}
		fmt.Println("The data from before is in " + saved)
	}
	cmd := exec.Command("apt-get", "install", "-y", "-q", deb)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "IWOS_BACKED_UP=1")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("apt-get: %w", err)
	}
	b, err := os.ReadFile(confFile)
	if err != nil {
		return err
	}
	if err := waitUp(readConf(b), time.Minute); err != nil {
		return err
	}
	fmt.Println("Updated to " + next + ". Agents are updated from the panel, on each server's Setup tab.")
	return nil
}

// checkPackage makes sure a package is a release of ours, and gives its version.
func checkPackage(deb, key string) (string, error) {
	pub, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("this build has no release key, so it can't check updates. Install the package with apt instead")
	}
	b, err := os.ReadFile(deb)
	if err != nil {
		return "", err
	}
	s, err := os.ReadFile(deb + ".sig")
	if err != nil {
		return "", err
	}
	v, text, _ := strings.Cut(strings.TrimSpace(string(s)), " ")
	sig, err := base64.StdEncoding.DecodeString(text)
	h := sha256.Sum256(b)
	if err != nil || !ed25519.Verify(pub, wire.ReleaseText(v, "panel-"+runtime.GOARCH, hex.EncodeToString(h[:])), sig) {
		return "", errors.New("the package isn't signed with the release key this panel was built with, so it isn't installed")
	}
	return v, nil
}

func runToken() error {
	if err := needRoot(); err != nil {
		return err
	}
	fmt.Print("Only needed while the repository is private. Make a fine-grained token at https://github.com/settings/personal-access-tokens/new\nGive it only the repository " + repo + ", with Contents: Read-only.\nToken: ")
	off := exec.Command("stty", "-echo")
	off.Stdin = os.Stdin
	hidden := off.Run() == nil
	s, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if hidden {
		on := exec.Command("stty", "echo")
		on.Stdin = os.Stdin
		_ = on.Run()
		fmt.Println()
	}
	if s = strings.TrimSpace(s); s == "" {
		return errors.Join(err, errors.New("no token was entered"))
	}
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tokenFile, []byte(s+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Println("Saved. Now: sudo iwos-panel update")
	return nil
}
