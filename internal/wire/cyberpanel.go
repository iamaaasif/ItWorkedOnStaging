package wire

import (
	"errors"
	"regexp"
	"strings"
)

// Operations that ask a server's own CyberPanel to do something. The agent
// talks to it on the same machine. The token stays there; the panel passes it
// on once and never keeps it.
const (
	OpCyber           = "cyberpanel.status"
	OpCyberConnect    = "cyberpanel.connect"
	OpCyberDisconnect = "cyberpanel.disconnect"
	OpCyberSites      = "cyberpanel.sites"
	OpCyberBoxes      = "cyberpanel.boxes"
	OpCyberSiteAdd    = "cyberpanel.site.add"
	OpCyberSiteDelete = "cyberpanel.site.delete"
	OpCyberSSL        = "cyberpanel.ssl"
	OpCyberBoxSave    = "cyberpanel.box.save"
	OpCyberBoxDelete  = "cyberpanel.box.delete"
)

// ThroughCyberPanel lists what a watch-only agent does once CyberPanel is
// connected on that server. Without the connection each of them is refused.
var ThroughCyberPanel = map[string]bool{
	OpCyberSites: true, OpCyberBoxes: true, OpCyberSiteAdd: true, OpCyberSiteDelete: true,
	OpCyberSSL: true, OpCyberBoxSave: true, OpCyberBoxDelete: true,
}

type CyberStatus struct {
	Found     bool   `json:"found"`
	Version   string `json:"version"`
	Connected bool   `json:"connected"`
	Since     int64  `json:"since"`
}

type CyberConnect struct {
	// Token is the API token of CyberPanel's admin, or on 2.x, which doesn't
	// show the token, admin's password to work it out from.
	Token string `json:"token"`
}

type CyberSites struct {
	Sites    []CyberSite `json:"sites"`
	Packages []string    `json:"packages"`
	PHP      []string    `json:"php"`
}

type CyberSite struct {
	Domain   string      `json:"domain"`
	Package  string      `json:"package"`
	Owner    string      `json:"owner"`
	State    string      `json:"state"`
	Disk     string      `json:"disk"`
	Cert     CyberCert   `json:"cert"`
	Children []CyberSite `json:"children"`
}

type CyberCert struct {
	Until  int64 `json:"until"`  // 0 when there is none
	Public bool  `json:"public"` // false when the server signed it itself
}

type CyberDomain struct {
	Domain string `json:"domain"`
	Child  bool   `json:"child"`
}

type CyberSiteAdd struct {
	Domain  string `json:"domain"`
	Parent  string `json:"parent"` // set for a child domain
	Package string `json:"package"`
	PHP     string `json:"php"` // such as 8.3
	Email   string `json:"email"`
}

type CyberBox struct {
	Address  string `json:"address"`
	Disk     string `json:"disk,omitempty"`
	Password string `json:"password,omitempty"`
	New      bool   `json:"new,omitempty"`
}

var (
	rePackage = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. -]{0,49}$`)
	reCyPHP   = regexp.MustCompile(`^[5-9]\.[0-9]$`)
)

// cyberHost is stricter than ValidHost, because CyberPanel puts these names
// into command lines.
func cyberHost(h string) bool {
	return ValidHost(h) && !strings.HasPrefix(h, "*") && strings.Contains(h, ".") && h != "cyberpanel.website" && !strings.HasSuffix(h, ".cyberpanel.website")
}

func (d CyberDomain) Validate() error {
	if !cyberHost(d.Domain) {
		return errors.New("enter a domain such as example.com")
	}
	return nil
}

func (s CyberSiteAdd) Validate() error {
	switch {
	case !cyberHost(s.Domain):
		return errors.New("enter a domain such as example.com")
	case s.Parent != "" && !cyberHost(s.Parent):
		return errors.New("pick the website it belongs to")
	case !reCyPHP.MatchString(s.PHP):
		return errors.New("pick a PHP version")
	case s.Parent == "" && !rePackage.MatchString(s.Package):
		return errors.New("pick a package")
	case s.Parent == "" && (!ValidAddress(s.Email) || strings.Contains(s.Email, "--")):
		return errors.New("enter an email address for the site's owner")
	}
	return nil
}

func (b CyberBox) Validate() error {
	if !ValidAddress(b.Address) || !cyberHost(b.Address[strings.LastIndex(b.Address, "@")+1:]) {
		return errors.New("enter an address such as name@example.com")
	}
	if b.Password == "" {
		return nil
	}
	if len(b.Password) < 10 || len(b.Password) > 72 {
		return errors.New("use a password of 10 to 72 characters")
	}
	// CyberPanel turns away API requests that hold any of these.
	for _, bad := range []string{";", "&&", "|", "...", "`", "$", "../", "- -", "\n"} {
		if strings.Contains(b.Password, bad) {
			return errors.New("CyberPanel's API doesn't take ; | $ ` && or ... in a password")
		}
	}
	return nil
}
