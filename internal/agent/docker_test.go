package agent

import (
	"strings"
	"testing"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

func TestDotenvKeepsTheRest(t *testing.T) {
	old := "# notes\nA=1\n\nexport B='two words' # why\nC=\"x\n y\"\nD=last"
	for _, v := range []string{"plain", "", "with space", `it's`, `"quoted"`, "$HOME and ${X}", "a#b #c", "two\nlines", `back\slash`, "it's \"both\" $1\nand `more`"} {
		got := editDotenv(old, []wire.EnvVar{{Key: "B", Value: v}, {Key: "NEW", Value: v}}, []string{"C"})
		vars, _ := parseDotenv(got)
		if value(vars, "B") != v || value(vars, "NEW") != v {
			t.Errorf("%q came back as %q and %q\n%s", v, value(vars, "B"), value(vars, "NEW"), got)
		}
		if !strings.HasPrefix(got, "# notes\nA=1\n\n") || strings.Contains(got, "C=") || value(vars, "D") != "last" || len(vars) != 4 {
			t.Errorf("other lines changed:\n%s", got)
		}
	}
	if got := editDotenv(old, nil, nil); got != old {
		t.Errorf("nothing to do changed it:\n%s", got)
	}
}

func TestKeepVersion(t *testing.T) {
	for _, c := range [][3]string{
		{"# n\nTAG=1\nA=1\n", "TAG=2\nA=2\n", "# n\nTAG=2\nA=1\n"},
		{"TAG='2' # same\n", "TAG=2\n", "TAG='2' # same\n"},
		{"A=1\n", "TAG=2\n", "A=1\nTAG=2\n"},
		{"A=1\nTAG=1\n", "A=2\n", "A=1\n"},
	} {
		if got := keepVersion(c[0], c[1], "TAG"); got != c[2] {
			t.Errorf("%q over %q gave %q", c[0], c[1], got)
		}
	}
	if got := keepVersion("TAG=1\n", "TAG=2\n", ""); got != "TAG=1\n" {
		t.Error(got)
	}
}

func TestMissingRoles(t *testing.T) {
	got := missingRoles("SET x;\nCREATE ROLE shop;\nALTER ROLE shop WITH SUPERUSER;\nCREATE ROLE \"my app\";\nALTER ROLE \"my app\" WITH LOGIN;\nGRANT a TO b;\n", []string{"shop"})
	if got != "SET x;\nCREATE ROLE \"my app\";\nALTER ROLE \"my app\" WITH LOGIN;\n" {
		t.Error(got)
	}
}

func TestOwnFolder(t *testing.T) {
	for dir, want := range map[string]bool{"/opt/shop": true, "/srv/iwos/docker/x": true, "/home/bob/shop": true, "/home/bob": false, "/root": false, "/opt": false, "/var/www": false, "/usr/local": false} {
		if ownFolder(dir) != want {
			t.Errorf("%s: want %v", dir, want)
		}
	}
}

func TestDockerSpec(t *testing.T) {
	ok := wire.DockerSpec{DockerRef: wire.DockerRef{Project: "shop", Dir: "/opt/shop", Files: []string{"/opt/shop/compose.yml"}}, VersionVar: "TAG", HealthSecs: 30}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func(*wire.DockerSpec){
		"project":      func(s *wire.DockerSpec) { s.Project = "--help" },
		"relative":     func(s *wire.DockerSpec) { s.Dir = "opt" },
		"up and out":   func(s *wire.DockerSpec) { s.Files = []string{"/opt/shop/../../etc/x"} },
		"script":       func(s *wire.DockerSpec) { s.Script = "../deploy.sh" },
		"flag":         func(s *wire.DockerSpec) { s.Script = "-c" },
		"far health":   func(s *wire.DockerSpec) { s.Health = "http://169.254.169.254/" },
		"variable":     func(s *wire.DockerSpec) { s.VersionVar = "A B" },
		"value":        func(s *wire.DockerSpec) { s.Vars = []wire.EnvVar{{Key: "A", Value: "x\ny"}} },
		"service":      func(s *wire.DockerSpec) { s.Migrate = "--rm" },
		"back only":    func(s *wire.DockerSpec) { s.Back = "rollback.sh" },
		"no wait time": func(s *wire.DockerSpec) { s.HealthSecs = 0 },
	} {
		s := ok
		if change(&s); s.Validate() == nil {
			t.Errorf("%s is accepted", what)
		}
	}
	for op := range wire.ReadOnly {
		if strings.HasPrefix(op, "docker.") && !strings.Contains("docker.list docker.info docker.logs docker.env docker.file docker.images docker.db docker.db.tables docker.db.rows docker.db.query docker.db.slow docker.db.count", op) {
			t.Errorf("%s works on a watch-only server", op)
		}
	}
}
