package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Backups of MongoDB, and changes to its documents. A dump has the files that
// mongodump makes, so mongorestore can read them too: NAME.bson with the
// documents and NAME.metadata.json with options and indexes.

const mongoBatch = 4 << 20 // bytes of documents sent at once

// mongoColl is a collection as listCollections shows it.
type mongoColl struct {
	Name    string   `bson:"name"`
	Type    string   `bson:"type"`
	Options bson.D   `bson:"options"`
	Indexes []bson.D `bson:"-"`
}

type mongoMeta struct {
	Options bson.D   `bson:"options"`
	Indexes []bson.D `bson:"indexes"`
	Name    string   `bson:"collectionName"`
	Type    string   `bson:"type"`
}

func (c *mongoConn) has(ctx context.Context, db string) (bool, error) {
	l := &wire.DockerDBServer{}
	if err := c.names(ctx, nil, l); err != nil {
		return false, err
	}
	return slices.ContainsFunc(l.Databases, func(d wire.DockerDBName) bool { return strings.EqualFold(d.Name, db) }), nil
}

// colls lists what a database holds. MongoDB's own collections are made anew
// by themselves.
func (c *mongoConn) colls(ctx context.Context, db string) ([]mongoColl, error) {
	var out []mongoColl
	var bad error
	err := c.each(ctx, db, bson.D{{Key: "listCollections", Value: 1}}, func(d bson.Raw) bool {
		x := mongoColl{Type: "collection"}
		if bad = bson.Unmarshal(d, &x); bad != nil {
			return false
		}
		if !strings.HasPrefix(x.Name, "system.") {
			out = append(out, x)
		}
		return true
	})
	return out, errors.Join(err, bad)
}

func (c *mongoConn) dump(ctx context.Context, db, dir string, line func(string)) (version string, err error) {
	if slices.Contains([]string{"admin", "config", "local"}, db) {
		return "", errors.New("this database is MongoDB's own")
	}
	if r, err := c.run(ctx, "admin", bson.D{{Key: "buildInfo", Value: 1}}); err == nil {
		version, _ = r.Lookup("version").StringValueOK()
	}
	r, err := c.run(ctx, db, bson.D{{Key: "dbStats", Value: 1}})
	if err != nil {
		return "", err
	}
	size, _ := r.Lookup("dataSize").AsInt64OK()
	if err := room(dir, size); err != nil {
		return "", err
	}
	if dir = filepath.Join(dir, "mongo"); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	l, err := c.colls(ctx, db)
	if err != nil {
		return "", err
	}
	c.batch = 1000
	defer func() { c.batch = 0 }()
	for _, x := range l {
		file := filepath.Join(dir, url.PathEscape(x.Name))
		m := mongoMeta{Options: x.Options, Indexes: []bson.D{}, Name: x.Name, Type: x.Type}
		if x.Type != "view" {
			if err := c.each(ctx, db, bson.D{{Key: "listIndexes", Value: x.Name}}, func(d bson.Raw) bool {
				var i bson.D
				if err = bson.Unmarshal(d, &i); err == nil {
					m.Indexes = append(m.Indexes, i)
				}
				return err == nil
			}); err != nil {
				return "", fmt.Errorf("%s: %w", x.Name, err)
			}
			n, err := c.dumpDocs(ctx, db, x.Name, file+".bson")
			if err != nil {
				return "", fmt.Errorf("%s: %w", x.Name, err)
			}
			line(fmt.Sprintf("%s: %d documents", x.Name, n))
		}
		b, err := bson.MarshalExtJSON(m, true, false)
		if err == nil {
			err = os.WriteFile(file+".metadata.json", b, 0o600)
		}
		if err != nil {
			return "", err
		}
	}
	return version, nil
}

func (c *mongoConn) dumpDocs(ctx context.Context, db, name, file string) (n int64, err error) {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	var bad error
	err = c.each(ctx, db, bson.D{{Key: "find", Value: name}, {Key: "batchSize", Value: 1000}, {Key: "sort", Value: bson.D{{Key: "$natural", Value: 1}}}}, func(d bson.Raw) bool {
		n++
		_, bad = w.Write(d)
		return bad == nil
	})
	return n, errors.Join(err, bad, w.Flush(), f.Close())
}

// change sends a command that writes, and looks for the errors that MongoDB
// reports inside an answer that says ok.
func (c *mongoConn) change(ctx context.Context, db string, cmd bson.D) (bson.Raw, error) {
	c.write = true
	defer func() { c.write = false }()
	r, err := c.run(ctx, db, cmd)
	if err != nil {
		return nil, err
	}
	if l, ok := r.Lookup("writeErrors").ArrayOK(); ok {
		if v, err := l.Values(); err == nil && len(v) > 0 {
			d, _ := v[0].DocumentOK()
			code, _ := d.Lookup("code").AsInt64OK()
			text, _ := d.Lookup("errmsg").StringValueOK()
			return r, &mongoError{int(code), text}
		}
	}
	if d, ok := r.Lookup("writeConcernError").DocumentOK(); ok {
		text, _ := d.Lookup("errmsg").StringValueOK()
		return r, errors.New(text)
	}
	return r, nil
}

func without(d bson.D, keys ...string) bson.D {
	return slices.DeleteFunc(slices.Clone(d), func(e bson.E) bool { return slices.Contains(keys, e.Key) })
}

// load puts a dump into a database. Over one that is there, everything is
// loaded next to it first and then takes its place, one collection at a time.
func (c *mongoConn) load(ctx context.Context, db, dir string, over bool, line func(string)) (err error) {
	files, err := filepath.Glob(filepath.Join(dir, "mongo", "*.metadata.json"))
	if err != nil {
		return err
	}
	drop := func(n string) error {
		_, err := c.change(ctx, db, bson.D{{Key: "drop", Value: n}})
		var no *mongoError
		if errors.As(err, &no) && no.code == 26 { // wasn't there
			return nil
		}
		return err
	}
	var before []mongoColl
	if over {
		if before, err = c.colls(ctx, db); err != nil {
			return err
		}
	}
	type part struct {
		mongoMeta
		file, temp string
	}
	var plain, special []part
	for _, f := range files {
		p := part{file: strings.TrimSuffix(f, ".metadata.json") + ".bson"}
		if err := bson.UnmarshalExtJSON([]byte(readFile(f)), true, &p.mongoMeta); err != nil {
			return fmt.Errorf("the backup can't be read: %w", err)
		}
		if p.temp = p.Name; p.Type != "collection" && p.Type != "" {
			special = append(special, p) // views, and time series: they can't be renamed
			continue
		}
		if over {
			p.temp = "iwos_new_" + randomHex(6)
		}
		plain = append(plain, p)
	}
	made := []string{}
	defer func() {
		if err == nil {
			return
		}
		stop := func() {}
		if ctx, stop = later(ctx); !over {
			_, e := c.change(ctx, db, bson.D{{Key: "dropDatabase", Value: 1}})
			err = errors.Join(err, e)
		}
		for _, n := range made {
			err = errors.Join(err, drop(n))
		}
		stop()
	}()
	for _, p := range plain {
		if over {
			made = append(made, p.temp)
		}
		n, err := c.loadColl(ctx, db, p.temp, p.mongoMeta, p.file)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		line(fmt.Sprintf("%s: %d documents", p.Name, n))
	}
	for _, p := range plain {
		if !over {
			break
		}
		if slices.ContainsFunc(before, func(x mongoColl) bool { return x.Name == p.Name && x.Type != "collection" }) {
			if err := drop(p.Name); err != nil {
				return err
			}
		}
		if _, err := c.change(ctx, "admin", bson.D{{Key: "renameCollection", Value: db + "." + p.temp}, {Key: "to", Value: db + "." + p.Name}, {Key: "dropTarget", Value: true}}); err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		made = made[1:]
	}
	for _, x := range before { // what came after the backup, and what is made anew below
		if !slices.ContainsFunc(plain, func(p part) bool { return p.Name == x.Name }) {
			if err := drop(x.Name); err != nil {
				return err
			}
		}
	}
	// A view can build on another one, but MongoDB doesn't mind the order.
	for _, p := range special {
		if _, err := c.loadColl(ctx, db, p.Name, p.mongoMeta, p.file); err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
	}
	if over {
		line("The backup took the place of what was in " + db)
	}
	return nil
}

func (c *mongoConn) loadColl(ctx context.Context, db, name string, m mongoMeta, file string) (n int64, err error) {
	if _, err := c.change(ctx, db, append(bson.D{{Key: "create", Value: name}}, without(m.Options, "uuid", "autoIndexId", "create")...)); err != nil {
		return 0, err
	}
	if m.Type == "view" {
		return 0, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	docs, size := bson.A{}, 0
	send := func() error {
		if len(docs) == 0 {
			return nil
		}
		cmd := bson.D{{Key: "insert", Value: name}, {Key: "documents", Value: docs}, {Key: "ordered", Value: true}, {Key: "bypassDocumentValidation", Value: true}}
		_, err := c.change(ctx, db, cmd)
		n += int64(len(docs))
		docs, size = docs[:0], 0
		return err
	}
	for {
		d, err := bson.ReadDocument(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return n, err
		}
		if size+len(d) > mongoBatch || len(docs) == 1000 {
			if err := send(); err != nil {
				return n, err
			}
		}
		docs, size = append(docs, d), size+len(d)
	}
	if err := send(); err != nil {
		return n, err
	}
	indexes := bson.A{}
	for _, i := range m.Indexes {
		if !slices.Contains(i, bson.E{Key: "name", Value: "_id_"}) {
			indexes = append(indexes, without(i, "ns", "background"))
		}
	}
	if len(indexes) == 0 {
		return n, nil
	}
	_, err = c.change(ctx, db, bson.D{{Key: "createIndexes", Value: name}, {Key: "indexes", Value: indexes}})
	return n, err
}

// mongoCount says how many documents a change is about.
func mongoCount(ctx context.Context, w wire.MongoWrite) (int64, error) {
	if err := w.Validate(); err != nil {
		return 0, err
	}
	f, err := mongoFilter(w.Filter)
	if err != nil {
		return 0, err
	}
	if _, err := mongoChange(w); err != nil {
		return 0, err
	}
	return inDB(ctx, w.On, looking[int64]{mongo: func(ctx context.Context, c *mongoConn) (int64, error) {
		r, err := c.run(ctx, w.On.Name, bson.D{{Key: "count", Value: w.Table}, {Key: "query", Value: f}, {Key: "maxTimeMS", Value: dockerReadTime.Milliseconds()}})
		if err != nil {
			return 0, err
		}
		n, _ := r.Lookup("n").AsInt64OK()
		return n, nil
	}})
}

// mongoChange reads what is to be set or added.
func mongoChange(w wire.MongoWrite) (bson.A, error) {
	if w.Do != "update" && w.Do != "insert" {
		return nil, nil
	}
	text := strings.TrimSpace(w.Change)
	docs := bson.A{}
	if strings.HasPrefix(text, "[") && w.Do == "insert" {
		var in struct{ L []bson.D }
		if err := bson.UnmarshalExtJSON([]byte(`{"l":`+text+`}`), false, &in); err != nil {
			return nil, errors.New("write the documents as JSON, with quotes around names: " + err.Error())
		}
		for _, d := range in.L {
			docs = append(docs, d)
		}
	} else {
		var d bson.D
		if err := bson.UnmarshalExtJSON([]byte(text), false, &d); err != nil {
			return nil, errors.New("write this as JSON, with quotes around names: " + err.Error())
		}
		docs = append(docs, d)
	}
	if len(docs) == 0 {
		return nil, errors.New("write what to change")
	}
	for _, d := range docs {
		d := d.(bson.D)
		if err := noScript(d); err != nil {
			return nil, err
		}
		for _, e := range d {
			if op := strings.HasPrefix(e.Key, "$"); op != (w.Do == "update") {
				return nil, errors.New(`say what to set, such as {"$set": {"status": "paid"}}; a new document has plain names without $`)
			}
		}
		if w.Do == "update" && len(d) == 0 {
			return nil, errors.New("write what to change")
		}
	}
	return docs, nil
}

func mongoWrite(ctx context.Context, w wire.MongoWrite) (*wire.DBResult, error) {
	if err := w.Validate(); err != nil {
		return nil, err
	}
	if slices.Contains([]string{"admin", "config", "local"}, w.On.Name) {
		return nil, errors.New("this database is MongoDB's own")
	}
	f, err := mongoFilter(w.Filter)
	if err != nil {
		return nil, err
	}
	docs, err := mongoChange(w)
	if err != nil {
		return nil, err
	}
	p, err := findPlace(ctx, w.On)
	if err != nil {
		return nil, err
	}
	if p.engine != "mongo" {
		return nil, errors.New("this isn't a MongoDB")
	}
	ctx, cancel := context.WithTimeout(ctx, writeTime)
	defer cancel()
	s, err := p.open(ctx, w.On.Name, w.On.Login, true, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	defer s.done()
	var cmd bson.D
	switch w.Do {
	case "update":
		cmd = bson.D{{Key: "update", Value: w.Table}, {Key: "updates", Value: bson.A{bson.D{{Key: "q", Value: f}, {Key: "u", Value: docs[0]}, {Key: "multi", Value: true}}}}}
	case "delete":
		cmd = bson.D{{Key: "delete", Value: w.Table}, {Key: "deletes", Value: bson.A{bson.D{{Key: "q", Value: f}, {Key: "limit", Value: 0}}}}}
	case "insert":
		cmd = bson.D{{Key: "insert", Value: w.Table}, {Key: "documents", Value: docs}}
	case "drop":
		cmd = bson.D{{Key: "drop", Value: w.Table}}
	}
	start := time.Now()
	r, err := s.mongo.change(ctx, w.On.Name, cmd)
	if err != nil {
		return nil, err
	}
	out := &wire.DBResult{Ms: time.Since(start).Milliseconds()}
	out.Changed, _ = r.Lookup("n").AsInt64OK()
	if n, ok := r.Lookup("nModified").AsInt64OK(); ok {
		out.Changed = n
	}
	return out, nil
}

// dumpMongo writes every database of a server, and its users, for the backup
// of the Docker app that it belongs to.
func (p *dbPlace) dumpMongo(ctx context.Context, dir string, line func(string)) ([]string, error) {
	if p.c.State != "running" {
		return nil, fmt.Errorf("the database in %s doesn't run, so it can't be backed up", p.name)
	}
	s, err := p.open(ctx, "admin", nil, false, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	defer s.done()
	defer context.AfterFunc(ctx, s.done)()
	var l wire.DockerDBServer
	if err := s.mongo.names(ctx, nil, &l); err != nil {
		if wantsLogin(err) {
			err = errLocked{err}
		}
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	names := []string{}
	for _, d := range l.Databases {
		if slices.Contains([]string{"admin", "config", "local"}, d.Name) {
			continue
		}
		if !dockerDB.MatchString(d.Name) {
			return nil, fmt.Errorf("the database name %q can't be backed up", d.Name)
		}
		if err := os.Mkdir(filepath.Join(dir, d.Name), 0o700); err != nil {
			return nil, err
		}
		if _, err := s.mongo.dump(ctx, d.Name, filepath.Join(dir, d.Name), func(string) {}); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		names = append(names, d.Name)
	}
	if _, err := s.mongo.dumpDocs(ctx, "admin", "system.users", filepath.Join(dir, "users.bson")); err != nil {
		line("Warning: the users of MongoDB aren't in the backup: " + err.Error())
		_ = os.Remove(filepath.Join(dir, "users.bson"))
	}
	line(fmt.Sprintf("Dumped %s from %s, %.1f MB", strings.Join(names, ", "), p.service, float64(treeSize(dir))/(1<<20)))
	return names, nil
}

func loadMongos(ctx context.Context, project string, d wire.DockerDBDump, dir string, line func(string)) error {
	s, err := readyMongo(ctx, project, d.Service)
	if err != nil {
		return err
	}
	defer s.done()
	defer context.AfterFunc(ctx, s.done)()
	for _, n := range d.Names {
		have, err := s.mongo.has(ctx, n)
		if err == nil {
			err = s.mongo.load(ctx, n, filepath.Join(dir, n), have, func(string) {})
		}
		if err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	line("Loaded " + strings.Join(d.Names, ", ") + " into " + d.Service)
	if err := s.mongo.loadUsers(ctx, filepath.Join(dir, "users.bson")); err != nil {
		line("Warning: the users of MongoDB weren't put back: " + err.Error())
	}
	return nil
}

// readyMongo waits for a MongoDB that has just been started. The image runs a
// private one first, to make the first user, and that isn't the container's
// main process.
func readyMongo(ctx context.Context, project, service string) (*dbSession, error) {
	wait, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		err := errors.New("it isn't there")
		if l, e := dbContainers(wait, project); e == nil {
			if i := slices.IndexFunc(l, func(p *dbPlace) bool { return p.service == service && p.engine == "mongo" }); i >= 0 {
				var s *dbSession
				if s, err = l[i].open(ctx, "admin", nil, true, math.MaxInt64); err == nil {
					if strings.HasPrefix(readFile(fmt.Sprintf("/proc/%d/comm", s.way.d.pid)), "mongod") {
						return s, nil
					}
					s.done()
				}
			}
		}
		select {
		case <-wait.Done():
			return nil, fmt.Errorf("the database in %s didn't start: %w", service, err)
		case <-time.After(time.Second):
		}
	}
}

// loadUsers brings back the users that a server doesn't have, with their
// passwords. MongoDB takes them through a collection of its choice.
func (c *mongoConn) loadUsers(ctx context.Context, file string) error {
	f, err := os.Open(file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	have := map[string]bool{}
	if err := c.each(ctx, "admin", bson.D{{Key: "find", Value: "system.users"}, {Key: "projection", Value: bson.D{{Key: "_id", Value: 1}}}}, func(d bson.Raw) bool {
		id, _ := d.Lookup("_id").StringValueOK()
		have[id] = true
		return true
	}); err != nil {
		return err
	}
	docs := bson.A{}
	for r := bufio.NewReader(f); ; {
		d, err := bson.ReadDocument(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if id, _ := d.Lookup("_id").StringValueOK(); !have[id] {
			docs = append(docs, d)
		}
	}
	if len(docs) == 0 {
		return nil
	}
	const temp = "iwos_users"
	defer func() { _, _ = c.change(ctx, "admin", bson.D{{Key: "drop", Value: temp}}) }()
	if _, err := c.change(ctx, "admin", bson.D{{Key: "insert", Value: temp}, {Key: "documents", Value: docs}}); err != nil {
		return err
	}
	_, err = c.change(ctx, "admin", bson.D{{Key: "_mergeAuthzCollections", Value: 1}, {Key: "tempUsersCollection", Value: "admin." + temp}, {Key: "drop", Value: false}, {Key: "db", Value: ""}})
	return err
}
