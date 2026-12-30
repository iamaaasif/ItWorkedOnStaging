//go:build box

package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func answer(url string) string {
	res, err := (&http.Client{Timeout: 2 * time.Second}).Get(url)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestRunning(t *testing.T) {
	b := newBox(t)
	b.sh("bash /root/existing.sh")
	find := func(name string) wire.RunApp {
		t.Helper()
		var l []wire.RunApp
		b.must(wire.OpRunList, struct{}{}, &l)
		i := slices.IndexFunc(l, func(x wire.RunApp) bool { return x.Name == name })
		if i < 0 {
			t.Fatalf("no %s in %+v", name, l)
		}
		return l[i]
	}
	shop, single, site := find("shop"), find("single"), find("oldsite")
	if shop.User != "ann" || shop.Home != "/home/ann/.pm2" || shop.Count != 2 || !shop.Reload || shop.State != "running" || shop.Memory < 20<<20 || shop.Dir != "/home/ann" && shop.Dir != "/home/ann/shop" {
		t.Fatalf("%+v", shop)
	}
	if single.Reload || !slices.Equal(single.Ports, []int{3402}) || single.Branch != "main" || strings.Join(single.Suggest, "|") != "git pull --ff-only|npm ci|npm run build" {
		t.Fatalf("%+v", single)
	}
	if site.Reload || site.LogFiles || site.State != "running" || time.Now().Unix()-site.Since > 60 || !slices.Equal(site.Ports, []int{3403}) {
		t.Fatalf("%+v", site)
	}
	// Nothing about the apps' secrets comes along.
	if raw, _ := json.Marshal([]any{shop, single}); strings.Contains(string(raw), "k1") {
		t.Fatal(string(raw))
	}

	// --- a cluster reloads without a gap
	stop, gaps := make(chan bool), make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				gaps <- n
				return
			case <-time.After(10 * time.Millisecond):
				if answer("http://127.0.0.1:3401/") != "one" {
					n++
				}
			}
		}
	}()
	b.must(wire.OpRunAction, wire.RunAction{RunRef: shop.RunRef, Action: "reload"}, nil)
	stop <- true
	if n := <-gaps; n > 0 {
		t.Fatalf("%d requests went wrong during a reload", n)
	}
	if now := find("shop"); now.Restarts != shop.Restarts+2 && now.Since == shop.Since {
		t.Fatalf("not reloaded: %+v", now)
	}
	b.refused(wire.OpRunAction, wire.RunAction{RunRef: single.RunRef, Action: "reload"}, "cluster mode")
	for _, x := range []wire.RunApp{single, site} {
		b.must(wire.OpRunAction, wire.RunAction{RunRef: x.RunRef, Action: "restart"}, nil)
		b.must(wire.OpRunAction, wire.RunAction{RunRef: x.RunRef, Action: "stop"}, nil)
		if s := find(x.Name).State; s != "stopped" {
			t.Fatal(x.Name, s)
		}
		b.must(wire.OpRunAction, wire.RunAction{RunRef: x.RunRef, Action: "start"}, nil)
	}
	b.refused(wire.OpRunAction, wire.RunAction{RunRef: wire.RunRef{Runner: "systemd", Name: "ssh"}, Action: "stop"}, "isn't on this server")

	// --- logs
	logs := func(r wire.RunRef) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var s strings.Builder
		_ = b.a.runLogs(ctx, r, func(v any) error { s.WriteString(v.(wire.LogLine).Line + "\n"); return nil })
		return s.String()
	}
	if s := logs(shop.RunRef); !strings.Contains(s, "up one") {
		t.Fatal(s)
	}
	if s := logs(site.RunRef); !strings.Contains(s, "site up") {
		t.Fatal(s)
	}
	unzip := func(r wire.RunRef) map[string]string {
		var raw bytes.Buffer
		if err := b.a.runLogZip(context.Background(), r, &raw); err != nil {
			t.Fatal(err)
		}
		z, err := zip.NewReader(bytes.NewReader(raw.Bytes()), int64(raw.Len()))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, f := range z.File {
			h, _ := f.Open()
			d, _ := io.ReadAll(h)
			out[f.Name] = string(d)
		}
		return out
	}
	if l := unzip(shop.RunRef); len(l) < 2 || !strings.Contains(l["shop-out-0.log"]+l["shop-out.log"], "up one") {
		t.Fatalf("%v", l)
	}
	if l := unzip(site.RunRef); !strings.Contains(l["oldsite.log"], "site up") {
		t.Fatalf("%v", l)
	}
	b.must(wire.OpRunLogDrop, shop.RunRef, nil)
	if n := find("shop").LogBytes; n > 200 {
		t.Fatalf("%d bytes left", n)
	}
	answer("http://127.0.0.1:3401/")
	b.soon("new lines after emptying", func() bool { return strings.Contains(logs(shop.RunRef), "asked") })
	b.refused(wire.OpRunLogDrop, site.RunRef, "journal")
	// A link in a log's place leads nowhere its user can't go.
	b.sh(`echo top-secret > /root/hidden && chmod 600 /root/hidden && chmod 711 /root; cp -a /home/ann/.pm2/logs/single-out.log /home/ann/keep; runuser -u ann -- ln -sfn /root/hidden /home/ann/.pm2/logs/single-out.log`)
	if s := logs(single.RunRef); strings.Contains(s, "top-secret") {
		t.Fatal("read a file of root")
	}
	_, _ = b.call(wire.OpRunLogDrop, single.RunRef, nil)
	if b.sh("cat /root/hidden") != "top-secret" {
		t.Fatal("emptied a file of root")
	}
	b.sh("mv -f /home/ann/keep /home/ann/.pm2/logs/single-out.log")

	// --- a service that logs to a file
	b.sh(`sed -i '/^User/a StandardOutput=append:/var/log/oldsite.log' /etc/systemd/system/oldsite.service && systemctl daemon-reload && systemctl restart oldsite && sleep 1`)
	if x := find("oldsite"); !x.LogFiles || x.LogBytes == 0 || !strings.Contains(logs(site.RunRef), "site up") {
		t.Fatalf("%+v", x)
	}
	b.must(wire.OpRunLogDrop, site.RunRef, nil)
	// One that root writes into a folder of the app's user, who can put a link
	// there while somebody reads it.
	b.sh(`echo top-secret > /root/hidden; runuser -u ann -- mkdir -p /home/ann/own; sed -i 's|^StandardOutput=.*|StandardOutput=append:/home/ann/own/site.log|' /etc/systemd/system/oldsite.service && systemctl daemon-reload && systemctl restart oldsite && sleep 1`)
	if !strings.Contains(unzip(site.RunRef)["site.log"], "site up") {
		t.Fatal("the log isn't in the download")
	}
	go func() {
		time.Sleep(700 * time.Millisecond)
		b.sh(`runuser -u ann -- bash -c 'mv /home/ann/own/site.log /home/ann/own/was; ln -s /root/hidden /home/ann/own/site.log'`)
	}()
	if s := logs(site.RunRef); !strings.Contains(s, "site up") || strings.Contains(s, "top-secret") {
		t.Fatal(s)
	}
	b.sh("sleep 1")
	swapped := runLog{"/home/ann/own/site.log", "root"}
	if _, _, err := swapped.reader(context.Background(), "cat"); err == nil {
		t.Fatal("a link was opened")
	}
	if swapped.empty(context.Background()) == nil || b.sh("cat /root/hidden") != "top-secret" {
		t.Fatal("emptied a file of root")
	}
	b.sh(`runuser -u ann -- mv -f /home/ann/own/was /home/ann/own/site.log`)
	b.must(wire.OpRunLogDrop, site.RunRef, nil)
	if n := find("oldsite").LogBytes; n != 0 {
		t.Fatalf("%d bytes left", n)
	}

	// --- updates
	push := func(v string) {
		b.sh(`runuser -u ann -- bash -ec 'export HOME=/home/ann; rm -rf /tmp/w; git clone -q /home/ann/shop.git /tmp/w; cd /tmp/w; echo ` + v + ` > version; git -c user.name=a -c user.email=a@b commit -qam ` + v + `; git push -q'`)
	}
	u := wire.RunUpdate{RunRef: shop.RunRef, Spec: wire.RunSpec{Dir: "/home/ann/shop", Commands: []string{"git pull --ff-only", "npm ci", "npm run build"}, After: "reload", Health: "http://127.0.0.1:3401/", HealthSecs: 10}}
	push("two")
	if log := b.must(wire.OpRunUpdate, u, nil); answer(u.Spec.Health) != "two" || !strings.Contains(log, "built with k1") {
		t.Fatalf("%s\n%s", answer(u.Spec.Health), log)
	}
	if o := b.sh("stat -c %U /home/ann/shop/built"); o != "ann" {
		t.Fatal(o)
	}
	for _, v := range []string{"sick", "crash"} { // answers 500, and doesn't start
		push(v)
		b.refused(wire.OpRunUpdate, u, "The version from before runs again")
		if s := answer(u.Spec.Health); s != "two" {
			t.Fatalf("after %s: %q", v, s)
		}
	}
	// A file changed on the server isn't lost.
	b.sh("runuser -u ann -- sh -c 'echo mine > /home/ann/shop/version'")
	b.refused(wire.OpRunUpdate, u, "git pull --ff-only failed")
	if s := b.sh("cat /home/ann/shop/version"); s != "mine" {
		t.Fatal(s)
	}
	b.sh("runuser -u ann -- /opt/node/bin/node /opt/pm2/node_modules/pm2/bin/pm2 kill; systemctl disable --now oldsite; rm /etc/systemd/system/oldsite.service; systemctl daemon-reload")
}
