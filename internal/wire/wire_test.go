package wire

import "testing"

func TestSpecValidate(t *testing.T) {
	good := AppSpec{Name: "shop-api", Node: "22", Repo: "git@bitbucket.org:team/app.git", Branch: "main", Start: "npm start", Port: 4100, HealthPath: "/health", HealthSecs: 10, MemoryMB: 256}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"https://github.com/a/b", "ssh://git@host:22/a/b.git", "git@host:~me/x.git"} {
		s := good
		s.Repo = r
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", r, err)
		}
	}
	bad := map[string]func(*AppSpec){
		"option as repo":   func(s *AppSpec) { s.Repo = "--upload-pack=x" },
		"ext transport":    func(s *AppSpec) { s.Repo = "ext::sh -c id" },
		"file":             func(s *AppSpec) { s.Repo = "file:///etc" },
		"password in url":  func(s *AppSpec) { s.Repo = "https://u:p@host/a" },
		"option as host":   func(s *AppSpec) { s.Repo = "ssh://-oProxyCommand=id/x" },
		"scp option":       func(s *AppSpec) { s.Repo = "-oProxyCommand=id@h:x" },
		"option as branch": func(s *AppSpec) { s.Branch = "-x" },
		"branch dots":      func(s *AppSpec) { s.Branch = "a..b" },
		"shell in branch":  func(s *AppSpec) { s.Branch = "a;id" },
		"path in name":     func(s *AppSpec) { s.Name = "../x" },
		"two-line start":   func(s *AppSpec) { s.Start = "a\nb" },
		"node path":        func(s *AppSpec) { s.Node = "22/../.." },
		"health newline":   func(s *AppSpec) { s.HealthPath = "/a\r\nX: y" },
		"low port":         func(s *AppSpec) { s.Port = 80 },
	}
	for name, change := range bad {
		s := good
		change(&s)
		if s.Validate() == nil {
			t.Errorf("%s accepted: %+v", name, s)
		}
	}
}

func TestCleanRel(t *testing.T) {
	for in, want := range map[string]string{"": ".", "/": ".", "../../etc": "etc", "a/./b/../c": "a/c", "/shared/": "shared"} {
		if got := CleanRel(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
