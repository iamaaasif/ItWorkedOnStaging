package panel

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var reTag = regexp.MustCompile(`^[a-z0-9][a-z0-9 ._-]{0,29}$`)

// tags returns the tags of all servers or all apps, by ID.
func (p *Panel) tags(ctx context.Context, kind string) (map[string][]string, error) {
	type row struct{ ref, tag string }
	l, err := rows(ctx, p.db, func(r *sql.Rows, v *row) error { return r.Scan(&v.ref, &v.tag) }, "SELECT ref,tag FROM tags WHERE kind=? ORDER BY tag", kind)
	m := map[string][]string{}
	for _, v := range l {
		m[v.ref] = append(m[v.ref], v.tag)
	}
	return m, err
}

func (p *Panel) handleTags(w http.ResponseWriter, r *http.Request, s *session) error {
	in, err := decode[struct {
		Kind, Ref string
		Tags      []string
	}](r)
	if err != nil {
		return err
	}
	var name string
	switch in.Kind {
	case "server":
		sv, err := p.server(r.Context(), in.Ref)
		if err != nil {
			return err
		}
		name = sv.Name
	case "app":
		a, err := p.app(r.Context(), targetID(in.Ref))
		if err != nil {
			return err
		}
		name, in.Ref = a.Name, strconv.FormatInt(a.ID, 10)
	default:
		return errNotFound
	}
	tags := []string{}
	for _, t := range in.Tags {
		if t = strings.ToLower(strings.TrimSpace(t)); t == "" || slices.Contains(tags, t) {
			continue
		}
		if !reTag.MatchString(t) {
			return userErr(400, "Tags can have letters, digits, spaces, dots and dashes, up to 30 characters.")
		}
		tags = append(tags, t)
	}
	if len(tags) > 20 {
		return userErr(400, "Up to 20 tags fit.")
	}
	tx, err := p.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM tags WHERE kind=? AND ref=?", in.Kind, in.Ref); err != nil {
		return err
	}
	for _, t := range tags {
		if _, err := tx.Exec("INSERT INTO tags(kind,ref,tag) VALUES(?,?,?)", in.Kind, in.Ref, t); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.log(r, s, in.Kind+".tags", name, strings.Join(tags, ", "))
	return reply(w, tags)
}

// Link ties something in DigitalOcean to a product.
type Link struct {
	ProductID   int64  `json:"productId"`
	Environment string `json:"environment"`
	Kind        string `json:"kind"` // platform or cluster
	Ref         string `json:"ref"`
	Name        string `json:"name"`
}

func (p *Panel) links(ctx context.Context, product int64) ([]Link, error) {
	return rows(ctx, p.db, func(r *sql.Rows, l *Link) error {
		return r.Scan(&l.ProductID, &l.Environment, &l.Kind, &l.Ref, &l.Name)
	}, "SELECT product_id,environment,kind,ref,name FROM product_links WHERE (?=0 OR product_id=?) AND "+inProducts(ctx, "product_id")+" ORDER BY name", product, product)
}

func (p *Panel) handleLinks(w http.ResponseWriter, r *http.Request, s *session) error {
	l, err := p.links(r.Context(), 0)
	if err != nil {
		return err
	}
	return reply(w, l)
}

// handleLink adds or takes away a link. Nothing in DigitalOcean changes.
func (p *Panel) handleLink(w http.ResponseWriter, r *http.Request, s *session) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	in, err := decode[struct {
		Link
		On bool
	}](r)
	if err != nil {
		return err
	}
	v, err := p.product(r.Context(), id)
	if err != nil {
		return err
	}
	if in.Environment != "production" && in.Environment != "staging" {
		return userErr(400, "Pick production or staging.")
	}
	if !in.On {
		_, err := p.db.ExecContext(r.Context(), "DELETE FROM product_links WHERE product_id=? AND environment=? AND kind=? AND ref=?", id, in.Environment, in.Kind, in.Ref)
		if err != nil {
			return err
		}
		p.log(r, s, "product.unlink", v.Name, in.Ref)
		return reply(w, nil)
	}
	name, do := "", p.doState()
	switch in.Kind {
	case "platform":
		for _, a := range do.Apps {
			if a.ID == in.Ref {
				name = a.Spec.Name
			}
		}
	case "cluster":
		for _, d := range do.Databases {
			if d.ID == in.Ref {
				name = d.Name
			}
		}
	}
	if name == "" {
		return errNotFound
	}
	if _, err := p.db.ExecContext(r.Context(), "INSERT INTO product_links(product_id,environment,kind,ref,name) VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET name=excluded.name",
		id, in.Environment, in.Kind, in.Ref, name); err != nil {
		return err
	}
	p.log(r, s, "product.link", v.Name, name)
	return reply(w, nil)
}
