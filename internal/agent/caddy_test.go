package agent

import (
	"encoding/json"
	"testing"
)

func TestCaddyImport(t *testing.T) {
	const mine = "{\n\temail me@example.com\n}\n\nshop.example {\n\treverse_proxy 127.0.0.1:3000\n}\n"
	with := withImport(mine, true)
	if !hasImport(with) || with[:len(mine)] != mine || withImport(with, true) != with {
		t.Fatalf("%q", with)
	}
	if got := withImport(with, false); got != mine {
		t.Fatalf("the file isn't what it was: %q", got)
	}
	if hasImport("# " + caddyImport) {
		t.Fatal("a comment counts as the line")
	}
}

func TestCaddySites(t *testing.T) {
	var c caddyConf
	if err := json.Unmarshal([]byte(`{"apps":{"http":{"servers":{
"srv0":{"listen":[":443"],"routes":[
 {"match":[{"host":["shop.example","www.shop.example"]}],"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"vars","root":"/srv"},{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:3000"}]}]}]}]},
 {"match":[{"host":["blog.example"]}],"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"reverse_proxy","transport":{"protocol":"fastcgi"},"upstreams":[{"dial":"unix//run/php.sock"}]}]}]}]}]},
"srv1":{"listen":[":80"],"routes":[{"handle":[{"handler":"file_server"}]},{"match":[{"host":["shop.example","old.example"]}],"handle":[]}]}}}}}`), &c); err != nil {
		t.Fatal(err)
	}
	l := c.sites("/etc/caddy/Caddyfile")
	if len(l) != 2 || l[0].Host != "shop.example" || l[0].Proxy != "http://127.0.0.1:3000" || l[0].Root != "/srv" || len(l[0].Aliases) != 2 || l[1].PHP != "yes" || l[1].Proxy != "" {
		t.Fatalf("%+v", l)
	}
}
