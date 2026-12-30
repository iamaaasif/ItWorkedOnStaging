package panel

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// AppDatabase is one app's database: on its own server, or in a managed cluster.
// An app has at most one, so its env vars never compete.
type AppDatabase struct {
	ID          int64  `json:"id"`
	AppID       int64  `json:"appId"`
	App         string `json:"app"`
	Cluster     string `json:"cluster"`
	ClusterName string `json:"clusterName"`
	Engine      string `json:"engine"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Name        string `json:"name"`
	User        string `json:"user"`
	password    string
	ca          string
}

func (d AppDatabase) wire() wire.Database {
	return wire.Database{Engine: d.Engine, Host: d.Host, Port: d.Port, Name: d.Name, User: d.User, Password: d.password, CA: d.ca}
}

// dbKeys are the env vars a linked database sets.
var dbKeys = []string{"DATABASE_URL", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_CA"}

func (d AppDatabase) env() map[string]string {
	host, port := d.Host, d.Port
	if host == "" {
		host, port = "127.0.0.1", 3306
	}
	u := url.URL{Scheme: "mysql", User: url.UserPassword(d.User, d.password), Host: fmt.Sprintf("%s:%d", host, port), Path: "/" + d.Name}
	if d.Engine == "pg" {
		u.Scheme = "postgresql"
	}
	if d.Cluster != "" {
		u.RawQuery = map[string]string{"pg": "sslmode=require", "mysql": "ssl-mode=REQUIRED"}[d.Engine]
	}
	m := map[string]string{"DATABASE_URL": u.String(), "DB_HOST": host, "DB_PORT": strconv.Itoa(port), "DB_NAME": d.Name, "DB_USER": d.User, "DB_PASSWORD": d.password}
	if d.ca != "" {
		m["DB_CA"] = d.ca
	}
	return m
}

func (p *Panel) databases(ctx context.Context, app int64) ([]AppDatabase, error) {
	l, err := rows(ctx, p.db, func(r *sql.Rows, d *AppDatabase) error {
		var box []byte
		if err := r.Scan(&d.ID, &d.AppID, &d.App, &d.Cluster, &d.ClusterName, &d.Engine, &d.Host, &d.Port, &d.Name, &d.User, &box, &d.ca); err != nil {
			return err
		}
		var err error
		d.password, err = p.vault.open(box, "database:"+d.Cluster+":"+d.Name)
		return err
	}, `SELECT d.id,d.app_id,a.name,d.cluster,d.cluster_name,d.engine,d.host,d.port,d.name,d.user,d.password,d.ca
		FROM databases d JOIN apps a ON a.id=d.app_id WHERE (?=0 OR d.app_id=?) AND `+inApps(ctx, "d.app_id")+` ORDER BY a.name`, app, app)
	return l, err
}

func (p *Panel) handleDatabases(w http.ResponseWriter, r *http.Request, s *session) error {
	id, _ := strconv.ParseInt(r.URL.Query().Get("app"), 10, 64)
	l, err := p.databases(r.Context(), id)
	if err != nil {
		return err
	}
	return reply(w, l)
}

func (p *Panel) handleDatabaseAdd(w http.ResponseWriter, r *http.Request, s *session) error {
	a, err := p.liveApp(r)
	if err != nil {
		return err
	}
	in, err := decode[struct{ Cluster string }](r)
	if err != nil {
		return err
	}
	if in.Cluster != "" && !reUUID.MatchString(in.Cluster) {
		return errNotFound
	}
	if err := p.busy(r.Context(), a.ID); err != nil {
		return err
	}
	if have, err := p.databases(r.Context(), a.ID); err != nil {
		return err
	} else if len(have) > 0 {
		return userErr(http.StatusConflict, a.Name+" already has a database.")
	}
	ip := clientIP(r)
	job, err := p.start(Job{Kind: "database", Title: "Add a database for " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			return p.addDatabase(ctx, a, in.Cluster, s.Name, ip, true, out)
		})
	if err != nil {
		return err
	}
	p.log(r, s, "database.add", a.Name, in.Cluster)
	return reply(w, job)
}

// addDatabase makes an app a database and puts the login in its env vars.
func (p *Panel) addDatabase(ctx context.Context, a *App, cluster, who, ip string, apply bool, out func(wire.Progress)) error {
	d := AppDatabase{AppID: a.ID, Cluster: cluster, Engine: "mysql", Name: strings.ReplaceAll(a.Name, "-", "_")}
	d.User = d.Name
	if cluster == "" {
		if err := p.ensureStack(ctx, a.ServerID, wire.Stack{MariaDB: true}, out); err != nil {
			return err
		}
		d.password = base32id(26)
	}
	if err := step(out, "Database", func(line func(string)) error {
		if cluster == "" {
			return p.within(ctx, wait3, a.ServerID, wire.OpDBCreate, wire.AppDB{App: a.Name, Database: d.wire()}, nil)
		}
		return p.clusterDatabase(ctx, a, &d, line)
	}); err != nil {
		return err
	}
	if _, err := p.db.Exec("INSERT INTO databases(app_id,cluster,cluster_name,engine,host,port,name,user,password,ca,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		a.ID, d.Cluster, d.ClusterName, d.Engine, d.Host, d.Port, d.Name, d.User, p.vault.seal(d.password, "database:"+d.Cluster+":"+d.Name), d.ca, now()); err != nil {
		return err
	}
	_, err := p.editEnv(ctx, who, ip, a.scope(), apply, "env.save", func(m map[string]storedVar) error {
		for k, v := range d.env() {
			m[k] = storedVar{v, k == "DATABASE_URL" || k == "DB_PASSWORD"}
		}
		return nil
	})
	return err
}

func (a *App) scope() scope { return scope{a.ProductID, a.ID, a.Environment, a.Name} }

// clusterDatabase makes a database and a user in a managed cluster, and lets the
// app's server in.
func (p *Panel) clusterDatabase(ctx context.Context, a *App, d *AppDatabase, line func(string)) error {
	c, err := p.doClient(ctx)
	if err != nil {
		return err
	}
	base := "/v2/databases/" + d.Cluster
	type conn struct {
		Host, User, Password string
		Port                 int
	}
	var got struct {
		Database struct {
			Name, Engine string
			Network      string `json:"private_network_uuid"`
			Connection   conn
			Private      conn `json:"private_connection"`
		}
	}
	if err := c.do(ctx, "GET", base, nil, &got); err != nil {
		return err
	}
	db := got.Database
	if db.Engine != "mysql" && db.Engine != "pg" {
		return userErr(http.StatusConflict, "The panel can create databases in MySQL and PostgreSQL clusters only. Add other logins as env vars.")
	}
	if a.Spec.Kind == wire.KindWordPress && db.Engine != "mysql" {
		return userErr(400, "WordPress needs a MySQL cluster.")
	}
	sv, err := p.server(noLimit(ctx), a.ServerID)
	if err != nil {
		return err
	}
	d.ClusterName, d.Engine, d.Host, d.Port = db.Name, db.Engine, db.Connection.Host, db.Connection.Port
	if sv.Droplet != nil && sv.Droplet.VPC != "" && sv.Droplet.VPC == db.Network && db.Private.Host != "" {
		d.Host, d.Port = db.Private.Host, db.Private.Port
		line("Using the private network")
	}
	if err := p.trustServer(ctx, c, base, sv, line); err != nil {
		return err
	}
	var ca struct{ CA struct{ Certificate string } }
	if err := c.do(ctx, "GET", base+"/ca", nil, &ca); err != nil {
		return err
	}
	pem, err := base64.StdEncoding.DecodeString(ca.CA.Certificate)
	if err != nil {
		return errors.New("DigitalOcean sent a certificate that can't be read")
	}
	d.ca = string(pem)
	// An earlier try may have made one or both already.
	var dbs struct{ Dbs []struct{ Name string } }
	if err := c.do(ctx, "GET", base+"/dbs", nil, &dbs); err != nil {
		return err
	}
	if slices.ContainsFunc(dbs.Dbs, func(x struct{ Name string }) bool { return x.Name == d.Name }) {
		return userErr(http.StatusConflict, "The cluster "+db.Name+" already has a database called "+d.Name+". The panel won't touch one it didn't make; add its login as env vars instead.")
	}
	var user struct {
		User struct{ Name, Password string }
	}
	if err := c.do(ctx, "POST", base+"/users", map[string]string{"name": d.User}, &user); err != nil {
		return err
	}
	d.password = user.User.Password
	if d.password == "" {
		return userErr(http.StatusConflict, "DigitalOcean didn't return the new user's password. The token needs the scope database:view_credentials.")
	}
	if err := c.do(ctx, "POST", base+"/dbs", map[string]string{"name": d.Name}, nil); err != nil {
		return err
	}
	line("Created the database " + d.Name + " and its user in " + db.Name)
	return p.call(ctx, a.ServerID, wire.OpDBGrant, wire.DBGrant{Database: d.wire(), AdminUser: db.Connection.User, AdminPassword: db.Connection.Password}, nil, progress(func(l wire.Progress) {
		if l.Line != "" {
			line(l.Line)
		}
	}))
}

// trustServer adds a server to a cluster's trusted sources. The list is only
// ever added to. An empty list means everyone is let in, and stays empty:
// adding one entry would shut out all the others.
func (p *Panel) trustServer(ctx context.Context, c doClient, base string, sv *Server, line func(string)) error {
	var fw struct {
		Rules []map[string]any `json:"rules"`
	}
	if err := c.do(ctx, "GET", base+"/firewall", nil, &fw); err != nil {
		return err
	}
	if len(fw.Rules) == 0 {
		line("Warning: this cluster accepts connections from anywhere. Consider limiting its trusted sources in DigitalOcean.")
		return nil
	}
	rule := map[string]any{"type": "ip_addr", "value": sv.IP}
	if sv.Droplet != nil {
		rule = map[string]any{"type": "droplet", "value": strconv.FormatInt(sv.Droplet.ID, 10)}
	}
	for _, r := range fw.Rules {
		if r["type"] == rule["type"] && r["value"] == rule["value"] {
			return nil
		}
	}
	line("Adding " + sv.Name + " to the cluster's trusted sources")
	return c.do(ctx, "PUT", base+"/firewall", map[string]any{"rules": append(fw.Rules, rule)}, nil)
}

func (p *Panel) databaseByID(ctx context.Context, target string) (*AppDatabase, *App, error) {
	l, err := p.databases(ctx, 0)
	if err != nil {
		return nil, nil, err
	}
	for i := range l {
		if l[i].ID == targetID(target) {
			a, err := p.app(ctx, l[i].AppID)
			return &l[i], a, err
		}
	}
	return nil, nil, errNotFound
}

func previewDatabaseRemove(p *Panel, ctx context.Context, target string) (*Preview, error) {
	d, a, err := p.databaseByID(ctx, target)
	if err != nil {
		return nil, err
	}
	pv := &Preview{Title: "Remove the database of " + a.Name, Type: d.Name, Verb: "Remove database", TwoFA: true,
		Goes: []string{"The env vars " + strings.Join(dbKeys, ", ") + " of " + a.Name}}
	if a.Spec.Kind == wire.KindWordPress {
		pv.Block = "WordPress can't run without its database. Delete the app instead."
		return pv, nil
	}
	if d.Cluster != "" {
		pv.Title, pv.Verb = "Unlink the database of "+a.Name, "Unlink"
		pv.Notes = []string{"The database " + d.Name + ", its user and all its data stay in " + d.ClusterName + ". The panel never deletes anything in a managed cluster."}
		return pv, nil
	}
	pv.Goes = append(pv.Goes, "The database "+d.Name+" on "+a.Server+", with all its tables")
	n, err := p.lastBackup(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	if n == nil {
		pv.Block = a.Name + " has no backup. Make one first, so there is a way back."
		return pv, nil
	}
	pv.Notes = []string{"A fresh backup is made first; if that fails, nothing is removed.", "To get it back, restore that backup."}
	return pv, nil
}

func runDatabaseRemove(p *Panel, ctx context.Context, s *session, target string) (*Job, error) {
	d, a, err := p.databaseByID(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := p.busy(ctx, a.ID); err != nil {
		return nil, err
	}
	return p.start(Job{Kind: "database", Title: "Remove the database of " + a.Name, AppID: a.ID, ServerID: a.ServerID, By: s.Name},
		func(ctx context.Context, out func(wire.Progress)) error {
			if d.Cluster == "" {
				if err := p.safetyBackup(ctx, a, "before removing the database", out); err != nil {
					return err
				}
				if err := step(out, "Remove", func(func(string)) error {
					return p.within(ctx, wait3, a.ServerID, wire.OpDBDrop, wire.AppDB{App: a.Name, Database: wire.Database{Name: d.Name}}, nil)
				}); err != nil {
					return err
				}
			}
			if _, err := p.db.Exec("DELETE FROM databases WHERE id=?", d.ID); err != nil {
				return err
			}
			_, err := p.editEnv(ctx, s.Name, "", a.scope(), false, "env.save", func(m map[string]storedVar) error {
				for _, k := range dbKeys {
					delete(m, k)
				}
				return nil
			})
			return err
		})
}
