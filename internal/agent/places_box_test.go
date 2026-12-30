//go:build box

package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func (b box) list(at wire.Place) (names []string, err error) {
	b.Helper()
	var l wire.FileList
	if _, err = b.call(wire.OpPlaceList, at, &l); err != nil {
		return nil, err
	}
	for _, e := range l.Entries {
		names = append(names, e.Name)
	}
	return names, nil
}

func (b box) read(at wire.Place) (string, error) {
	var c wire.FileChunk
	_, err := b.call(wire.OpPlaceRead, wire.PlaceRead{Place: at}, &c)
	return string(c.Data), err
}

func (b box) zipped(at wire.Place) map[string]string {
	b.Helper()
	var size wire.PlaceSize
	b.must(wire.OpPlaceSize, at, &size)
	body, _ := json.Marshal(at)
	var all []byte
	if _, err := b.a.handle(context.Background(), wire.OpPlaceZip, body, func(v any) error { all = append(all, v.(wire.Bytes).Data...); return nil }); err != nil {
		b.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(all), int64(len(all)))
	if err != nil {
		b.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			b.Fatal(err)
		}
		d, err := io.ReadAll(r)
		if err != nil {
			b.Fatal(err)
		}
		out[f.Name] = f.Mode().String()[:1] + string(d)
	}
	if size.Files == 0 {
		b.Error("nothing was counted")
	}
	return out
}

func TestPlaces(t *testing.T) {
	b := newBox(t)
	b.sh(`rm -rf /opt/look; mkdir -p /opt/look/sub/deep /opt/look/empty /var/lib/iwos-panel; cd /opt/look
echo hello > a.txt; echo SECRET=1 > .env; printf 'x\ny\n' > 'odd name é.txt'; echo deep > sub/deep/f.sh; chmod 755 sub/deep/f.sh
ln -s /opt/look/a.txt abs; ln -s ../a.txt sub/rel; ln -s sub/deep dirlink; ln -s loop2 loop1; ln -s loop1 loop2; ln -s nowhere broken
ln -s /proc/self/environ env; ln -s /var/lib/iwos-agent/agent.key key; ln -s /var/lib/iwos-agent agent; ln -s /etc/shadow hashes; ln -s /dev/zero zero
ln /etc/shadow hardlink; mkfifo pipe; mknod null c 1 3; echo KEY > /var/lib/iwos-agent/agent.key; echo DB > /var/lib/iwos-panel/panel.db
printf -- '-----BEGIN CERTIFICATE-----\nx\n-----BEGIN RSA PRIVATE KEY-----\nTOPSECRET\n' > tls.pem; printf -- '-----BEGIN PUBLIC KEY-----\nok\n' > pub.pem
mkdir -p bound; mount --bind /var/lib/iwos-agent bound`)
	t.Cleanup(func() {
		b.sh("umount /opt/look/bound; rm -rf /opt/look /var/lib/iwos-panel /var/lib/iwos-agent/agent.key")
	})
	b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeWatch}, nil) // looking works there too
	defer b.must(wire.OpModeSet, wire.Mode{Mode: wire.ModeManage}, nil)

	if l, err := b.list(wire.Place{Path: "/opt/look"}); err != nil || !slices.Contains(l, "odd name é.txt") || !slices.Contains(l, ".env") || !slices.Contains(l, "broken") {
		t.Fatal(l, err)
	}
	if l, err := b.list(wire.Place{Path: "/opt/look/dirlink"}); err != nil || !slices.Equal(l, []string{"f.sh"}) {
		t.Fatal(l, err)
	}
	for p, want := range map[string]string{"/opt/look/a.txt": "hello\n", "/opt/look/abs": "hello\n", "opt/look/sub/rel": "hello\n", "/opt/look/dirlink/f.sh": "deep\n", "/../../opt/look/a.txt": "hello\n", "/opt/look/pub.pem": "-----BEGIN PUBLIC KEY-----\nok\n"} {
		if got, err := b.read(wire.Place{Path: p}); err != nil || got != want {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
	for _, p := range []string{"/opt/look/env", "/opt/look/key", "/opt/look/hashes", "/opt/look/hardlink", "/opt/look/zero", "/opt/look/pipe", "/opt/look/null", "/opt/look/loop1", "/opt/look/broken", "/opt/look/tls.pem", "/opt/look",
		"/opt/look/bound/agent.key", "/opt/look/agent/agent.key", "/proc/1/environ", "/proc/self/root/etc/shadow", "/proc/1/root/opt/look/a.txt", "/sys/kernel/notes", "/dev/zero", "/etc/shadow", "/etc/shadow-", "/etc/gshadow", "/var/lib/iwos-panel/panel.db", ""} {
		if got, err := b.read(wire.Place{Path: p}); err == nil {
			t.Errorf("%s can be read: %.60q", p, got)
		}
	}
	for _, p := range []string{"/proc", "/sys", "/var/lib/iwos-agent", "/var/lib/iwos-agent/apps", "/opt/look/bound", "/opt/look/agent", "/var/lib/iwos-panel", "/opt/look/a.txt", "/opt/look/none"} {
		if got, err := b.list(wire.Place{Path: p}); err == nil {
			t.Errorf("%s can be listed: %q", p, got)
		}
	}

	z := b.zipped(wire.Place{Path: "/opt/look"})
	for name, want := range map[string]string{"a.txt": "-hello\n", ".env": "-SECRET=1\n", "sub/deep/f.sh": "-deep\n", "empty/": "d", "abs": "L/opt/look/a.txt", "sub/rel": "L../a.txt", "odd name é.txt": "-x\ny\n"} {
		if z[name] != want {
			t.Errorf("%s in the zip: %q", name, z[name])
		}
	}
	for name, text := range z {
		if strings.Contains(text, "KEY\n") && name != "pub.pem" || strings.Contains(text, "TOPSECRET") || strings.Contains(text, "root:") || strings.HasPrefix(name, "bound") {
			t.Errorf("%s is in the zip: %.80q", name, text)
		}
	}
	for _, want := range []string{"tls.pem: ", "hardlink: ", "pipe: ", "bound/: "} {
		if !strings.Contains(z["NOT IN THIS DOWNLOAD.txt"], want) {
			t.Errorf("not told about %s: %s", want, z["NOT IN THIS DOWNLOAD.txt"])
		}
	}
	b.sh("truncate -s 11G /opt/look/huge")
	if _, err := b.call(wire.OpPlaceSize, wire.Place{Path: "/opt/look"}, nil); err == nil || !strings.Contains(err.Error(), "10 GB") {
		t.Error(err)
	}
	packing.Lock()
	if _, err := b.call(wire.OpPlaceZip, wire.Place{Path: "/etc"}, nil); err == nil || !strings.Contains(err.Error(), "another folder") {
		t.Error(err)
	}
	packing.Unlock()
}

// A container's files are what it sees itself, also without a shell in it.
func TestDockerPlaces(t *testing.T) {
	b := newDockerBox(t)
	b.freshShop("1.1")
	b.sh(`docker rm -fv look-in look-off >/dev/null 2>&1; mkdir -p /root/look-vol /var/lib/iwos-agent; echo KEY > /var/lib/iwos-agent/agent.key; echo of the server > /root/host.txt
docker run -d --name look-in -v /root/look-vol:/data -v /var/lib/iwos-agent:/stolen -v /var/lib/iwos-agent/agent.key:/one.key -v /:/host:ro registry:2
docker create --name look-off registry:2
docker exec look-in sh -c 'echo in the volume > /data/v.txt; ln -s /root/host.txt /data/out; ln -s ../../../../../../root/host.txt /data/up; mkdir /root; echo of the container > /root/host.txt'`)
	t.Cleanup(func() { b.sh("docker rm -fv look-in look-off >/dev/null 2>&1; rm -rf /root/look-vol /root/host.txt") })
	at := func(p string) wire.Place { return wire.Place{Container: "look-in", Path: p} }
	for p, want := range map[string]string{"/data/v.txt": "in the volume\n", "/data/out": "of the container\n", "/data/up": "of the container\n", "/../../root/host.txt": "of the container\n"} {
		if got, err := b.read(at(p)); err != nil || got != want {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
	for _, p := range []string{"/stolen/agent.key", "/one.key", "/host/etc/shadow", "/etc/shadow", "/host/var/lib/iwos-agent/agent.key", "/proc/1/environ", "/proc/1/root/etc/passwd", "/dev/zero"} {
		if got, err := b.read(at(p)); err == nil {
			t.Errorf("%s can be read: %.60q", p, got)
		}
	}
	if z := b.zipped(at("/data")); z["v.txt"] != "-in the volume\n" {
		t.Errorf("%v", z)
	}
	if l, err := b.list(at("/")); err != nil || !slices.Contains(l, "data") || !slices.Contains(l, "etc") {
		t.Error(l, err)
	}
	for _, p := range []wire.Place{{Container: "look-off", Path: "/"}, {Container: "nobody", Path: "/"}, {Project: "shop", Container: "look-in", Path: "/"}, {Container: "shop-postgres-1", Path: "/"}, {Container: "../x", Path: "/"}, {Project: "shop", Path: "/"}} {
		if l, err := b.list(p); err == nil {
			t.Errorf("%+v: %v", p, l)
		}
	}
	if l, err := b.list(wire.Place{Project: "shop", Container: "shop-postgres-1", Path: "/var/lib"}); err != nil || !slices.Contains(l, "postgresql") {
		t.Error(l, err)
	}
}
