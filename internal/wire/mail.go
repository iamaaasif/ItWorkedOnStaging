package wire

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Operations on mail and on break-in protection.
const (
	OpMailApply   = "mail.apply"
	OpMailStatus  = "mail.status"
	OpMailQueue   = "mail.queue"
	OpMailLogs    = "mail.logs"
	OpMailBackup  = "mail.backup"
	OpMailRestore = "mail.restore"

	OpGuard      = "guard.get"
	OpGuardApply = "guard.apply"
	OpGuardBan   = "guard.ban"
)

// DKIMSelector names the signing key in DNS: <selector>._domainkey.<domain>.
const DKIMSelector = "iwos"

// MailPorts are open to the world on a mail server: mail from other servers,
// then sending and reading by people's mail apps. All of them use TLS.
const MailPorts = "25,465,587,993"

// MailSetup is everything about mail on one server. It is always sent whole.
type MailSetup struct {
	Relay  MailRelay   `json:"relay"`
	Server *MailServer `json:"server,omitempty"` // nil on servers that only send their own mail
}

// MailRelay carries outgoing mail. An empty Host means mail goes out directly
// from a mail server, and not at all from any other.
type MailRelay struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	From     string `json:"from"`           // sender of the server's own mail
	Test     string `json:"test,omitempty"` // send one test mail here
}

func (m MailRelay) validate(server bool) error {
	switch {
	case m.Host == "":
		return nil
	case !ValidHost(m.Host):
		return errors.New("the mail provider's server name isn't valid")
	case m.Port < 1 || m.Port > 65535:
		return errors.New("the mail port isn't valid")
	case strings.ContainsAny(m.User+m.Password, "\n\r\x00 \t") || strings.Contains(m.User, ":"):
		return errors.New("the mail login has characters that can't be used")
	case !server && !ValidAddress(m.From):
		return errors.New("enter the address mail should come from")
	case m.Test != "" && !ValidAddress(m.Test):
		return errors.New("the address for the test mail isn't valid")
	}
	return nil
}

// MailServer receives mail for its domains and lets people read and send it.
type MailServer struct {
	Host    string      `json:"host"` // such as mail.example.com
	Cert    string      `json:"cert"`
	Key     string      `json:"key"`
	Domains []string    `json:"domains"`
	Boxes   []Mailbox   `json:"boxes"`
	Aliases []MailAlias `json:"aliases"`
}

type Mailbox struct {
	Address string `json:"address"`
	Hash    string `json:"hash"`    // bcrypt; empty means nobody can sign in, but mail still arrives
	QuotaMB int    `json:"quotaMB"` // 0 is no limit
}

type MailAlias struct {
	From string   `json:"from"` // an address, or @domain for everything else sent there
	To   []string `json:"to"`
}

var (
	reLocal = regexp.MustCompile(`^[a-z0-9]([a-z0-9._+-]{0,62}[a-z0-9])?$`)
	reHash  = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)
)

func ValidAddress(a string) bool {
	l, d, ok := strings.Cut(a, "@")
	return ok && reLocal.MatchString(l) && !strings.Contains(l, "..") && ValidHost(d) && !strings.HasPrefix(d, "*")
}

func (m MailSetup) Validate() error {
	if err := m.Relay.validate(m.Server != nil); err != nil {
		return err
	}
	s := m.Server
	if s == nil {
		return nil
	}
	if !ValidHost(s.Host) || strings.HasPrefix(s.Host, "*") {
		return errors.New("the mail server's own name isn't valid")
	}
	if s.Cert == "" || s.Key == "" {
		return errors.New("the mail server needs a certificate first")
	}
	for _, d := range s.Domains {
		if !ValidHost(d) || strings.HasPrefix(d, "*") {
			return errors.New(d + " isn't a valid mail domain")
		}
	}
	ours := func(a string) bool {
		_, d, _ := strings.Cut(a, "@")
		return slices.Contains(s.Domains, d)
	}
	for _, b := range s.Boxes {
		if !ValidAddress(b.Address) || !ours(b.Address) {
			return errors.New(b.Address + " isn't an address on one of this server's mail domains")
		}
		if b.Hash != "" && !reHash.MatchString(b.Hash) || b.QuotaMB < 0 {
			return errors.New("the mailbox " + b.Address + " isn't set up right")
		}
	}
	for _, a := range s.Aliases {
		if !ValidAddress(a.From) && !ValidAddress("any"+a.From) || !ours(a.From) || len(a.To) == 0 || len(a.To) > 100 {
			return errors.New("the alias " + a.From + " isn't valid")
		}
		for _, t := range a.To {
			if !ValidAddress(t) {
				return errors.New(t + " isn't a valid address to forward to")
			}
		}
	}
	return nil
}

type MailApplied struct {
	DKIM map[string]string `json:"dkim"` // domain to the public key's DNS text
}

type MailStatus struct {
	Services []Service        `json:"services"`
	Queue    []QueuedMail     `json:"queue"`
	Usage    map[string]int64 `json:"usage"`   // bytes by mailbox
	Port25   bool             `json:"port25"`  // whether mail can leave directly
	Trashed  []string         `json:"trashed"` // mailboxes that can still be brought back
}

type QueuedMail struct {
	ID     string `json:"id"`
	At     int64  `json:"at"`
	Bytes  int64  `json:"bytes"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

type MailQueue struct {
	Action string `json:"action"` // retry or delete
	ID     string `json:"id"`     // empty with retry means all
}

type MailBackup struct {
	Repo Repo `json:"repo"`
	Keep Keep `json:"keep"`
}

type MailRestore struct {
	Repo     Repo   `json:"repo"`
	Snapshot string `json:"snapshot"`
	Address  string `json:"address"`
}

// Guard blocks addresses that keep failing to get in, with fail2ban.
type Guard struct {
	On       bool     `json:"on"`
	Jails    []string `json:"jails"` // names from GuardJails
	MaxRetry int      `json:"maxRetry"`
	FindMins int      `json:"findMins"`
	BanMins  int      `json:"banMins"`
	Ignore   []string `json:"ignore"` // never blocked
	State    []Jail   `json:"state"`  // read only
}

type Jail struct {
	Name     string   `json:"name"`
	Failed   int      `json:"failed"` // failures being counted now
	Total    int      `json:"total"`  // blocked since fail2ban started
	Banned   []string `json:"banned"`
	External bool     `json:"external"` // set up by hand, not by the panel
}

// GuardJails are what can be watched.
var GuardJails = []string{"ssh", "web", "scan", "mail", "repeat"}

func (g Guard) Validate() error {
	for _, j := range g.Jails {
		if !slices.Contains(GuardJails, j) {
			return errors.New("there is no protection called " + j)
		}
	}
	for _, a := range g.Ignore {
		if !validAddr(a) {
			return errors.New(a + " isn't an address such as 203.0.113.4 or 10.0.0.0/8")
		}
	}
	switch {
	case g.MaxRetry < 2 || g.MaxRetry > 100:
		return errors.New("allow 2 to 100 failed tries")
	case g.FindMins < 1 || g.FindMins > 1440:
		return errors.New("count failures over 1 minute to 24 hours")
	case g.BanMins < 1 || g.BanMins > 525600:
		return errors.New("block for 1 minute to one year")
	}
	return nil
}

type GuardBan struct {
	Jail string `json:"jail"`
	IP   string `json:"ip"`
	Ban  bool   `json:"ban"` // false lifts it
}

func ValidIP(s string) bool { return validAddr(s) && !strings.Contains(s, "/") }
