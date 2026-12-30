package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// cfClient talks to Cloudflare: DNS records, and reading a zone's SSL mode.
type cfClient struct{ base, token string }

type Zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	NameServers []string `json:"name_servers"`
}

type Record struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Content  string `json:"content"`
	TTL      int    `json:"ttl"`
	Proxied  bool   `json:"proxied"`
	Priority *int   `json:"priority,omitempty"`
	Comment  string `json:"comment"`
}

// recordMark is written on every record the panel makes, so it can tell its own
// from ones people made.
const recordMark = "Managed by ItWorkedOnStaging"

func (r Record) ours() bool { return r.Comment == recordMark }

func (c cfClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return userErr(http.StatusBadGateway, "Cloudflare couldn't be reached.")
	}
	defer res.Body.Close()
	var ans struct {
		Success bool
		Errors  []struct {
			Code    int
			Message string
		}
		Result json.RawMessage
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&ans); err != nil {
		return userErr(http.StatusBadGateway, "Cloudflare answered "+res.Status+".")
	}
	if !ans.Success {
		msg := res.Status
		if len(ans.Errors) > 0 {
			msg = ans.Errors[0].Message
		}
		return userErr(http.StatusBadGateway, "Cloudflare says: "+msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(ans.Result, out)
}

func (c cfClient) zones(ctx context.Context) ([]Zone, error) {
	out := []Zone{}
	for page := 1; page <= 40; page++ {
		var l []Zone
		if err := c.do(ctx, "GET", fmt.Sprintf("/zones?per_page=50&page=%d", page), nil, &l); err != nil {
			return nil, err
		}
		out = append(out, l...)
		if len(l) < 50 {
			break
		}
	}
	slices.SortFunc(out, func(a, b Zone) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// zoneOf finds the zone a name belongs to; the longest match wins.
func (c cfClient) zoneOf(ctx context.Context, host string) (*Zone, error) {
	zs, err := c.zones(ctx)
	if err != nil {
		return nil, err
	}
	return matchZone(zs, host), nil
}

func matchZone(zs []Zone, host string) *Zone {
	var best *Zone
	for i, z := range zs {
		if (host == z.Name || strings.HasSuffix(host, "."+z.Name)) && (best == nil || len(z.Name) > len(best.Name)) {
			best = &zs[i]
		}
	}
	return best
}

func (c cfClient) records(ctx context.Context, zone, name string) ([]Record, error) {
	q := "/zones/" + zone + "/dns_records?per_page=100"
	if name != "" {
		q += "&name=" + url.QueryEscape(name)
	}
	out := []Record{}
	for page := 1; page <= 50; page++ {
		var l []Record
		if err := c.do(ctx, "GET", fmt.Sprintf("%s&page=%d", q, page), nil, &l); err != nil {
			return nil, err
		}
		out = append(out, l...)
		if len(l) < 100 {
			break
		}
	}
	return out, nil
}

// put creates a record, or changes the one whose ID it carries.
func (c cfClient) put(ctx context.Context, zone string, r Record) (string, error) {
	r.Comment = recordMark
	if r.TTL == 0 {
		r.TTL = 1
	}
	method, path, id := "POST", "/zones/"+zone+"/dns_records", r.ID
	if id != "" {
		method, path, r.ID = "PUT", path+"/"+id, ""
	}
	var got Record
	err := c.do(ctx, method, path, r, &got)
	return got.ID, err
}

func (c cfClient) remove(ctx context.Context, zone, id string) error {
	return c.do(ctx, "DELETE", "/zones/"+zone+"/dns_records/"+id, nil, nil)
}

func (p *Panel) cf(ctx context.Context) (cfClient, error) {
	tok, err := p.secret(ctx, "cf_token")
	if err != nil {
		return cfClient{}, err
	}
	if tok == "" {
		return cfClient{}, userErr(http.StatusConflict, "Connect Cloudflare in Settings first.")
	}
	return cfClient{p.cfg.CFBase, tok}, nil
}

func (p *Panel) handleCFToken(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct{ Token, Code string }](r)
	if err != nil {
		return err
	}
	if s.Role != "owner" {
		return userErr(http.StatusForbidden, "Only the owner can change this.")
	}
	in.Token = strings.TrimSpace(in.Token)
	if err := p.check2FA(r, s, in.Code); err != nil {
		return err
	}
	zones := []Zone{}
	if in.Token != "" {
		if zones, err = (cfClient{p.cfg.CFBase, in.Token}).zones(r.Context()); err != nil {
			return err
		}
		if len(zones) == 0 {
			return userErr(400, "That token works, but it can't see any domain. Give it Zone Read and DNS Edit on the domains the panel should manage.")
		}
	}
	if err := p.setSecret(r.Context(), "cf_token", in.Token); err != nil {
		return err
	}
	what := fmt.Sprintf("connected, %d domains", len(zones))
	if in.Token == "" {
		what = "disconnected"
	}
	p.log(r, s, "cloudflare.token", "Cloudflare", what)
	return reply(w, zones)
}

func (p *Panel) handleZones(w http.ResponseWriter, r *http.Request, s *session) error {
	tok, err := p.secret(r.Context(), "cf_token")
	if err != nil {
		return err
	}
	if tok == "" {
		return reply(w, map[string]any{"connected": false, "zones": []Zone{}})
	}
	if s.Limited { // the forms need to know that much
		return reply(w, map[string]any{"connected": true, "zones": []Zone{}})
	}
	zs, err := (cfClient{p.cfg.CFBase, tok}).zones(r.Context())
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"connected": true, "zones": zs})
}

func (p *Panel) handleRecords(w http.ResponseWriter, r *http.Request, s *session) error {
	c, err := p.cf(r.Context())
	if err != nil {
		return err
	}
	z := r.PathValue("doid")
	if !reUUID.MatchString(z) {
		return errNotFound
	}
	l, err := c.records(r.Context(), z, "")
	if err != nil {
		return err
	}
	var ssl struct{ Value string }
	_ = c.do(r.Context(), "GET", "/zones/"+z+"/settings/ssl", nil, &ssl) // needs a scope the token may lack
	return reply(w, map[string]any{"records": l, "ssl": ssl.Value})
}
