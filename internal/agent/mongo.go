package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// MongoDB has no read-only session, so what looks around in it only sends the
// commands in this file, none of which writes. Those that do are in
// mongo_backup.go. The official driver would add a third
// to the agent's size, keep more connections open and leave out the versions
// before 4.2. Only its BSON package is used.

const (
	mongoReadMost  = 48 << 20 // one answer holds up to 16 MB
	mongoShownMost = 8 << 20  // documents for one page
	mongoFields    = 60       // columns for one page
)

type mongoConn struct {
	net.Conn
	id     int32
	newest int // of the server's wire versions
	member bool
	write  bool
	batch  int // documents for each answer of a cursor; 20 when not set
}

type mongoError struct {
	code int
	text string
}

func (e *mongoError) Error() string { return e.text }

// run sends a command and gives the answer.
func (c *mongoConn) run(ctx context.Context, db string, cmd bson.D) (bson.Raw, error) {
	cmd = append(slices.Clone(cmd), bson.E{Key: "$db", Value: db})
	if c.member && !c.write { // a secondary only answers when it's told that this is fine
		cmd = append(cmd, bson.E{Key: "$readPreference", Value: bson.D{{Key: "mode", Value: "primaryPreferred"}}})
	}
	body, err := bson.Marshal(cmd)
	if err != nil {
		return nil, err
	}
	if end, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(end)
	} else {
		_ = c.SetDeadline(time.Time{})
	}
	c.id++
	const opMsg, head = 2013, 21
	out := make([]byte, head, head+len(body))
	binary.LittleEndian.PutUint32(out, uint32(head+len(body)))
	binary.LittleEndian.PutUint32(out[4:], uint32(c.id))
	binary.LittleEndian.PutUint32(out[12:], opMsg)
	if _, err := c.Write(append(out, body...)); err != nil {
		return nil, err
	}
	in := make([]byte, head)
	if _, err := io.ReadFull(c, in); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = errors.New("MongoDB closed the connection; it may be older than 3.6 or want TLS")
		}
		return nil, err
	}
	size := int(int32(binary.LittleEndian.Uint32(in))) - head
	if binary.LittleEndian.Uint32(in[12:]) != opMsg || in[20] != 0 || size < 5 || size > 17<<20 {
		return nil, errors.New("this doesn't answer like MongoDB")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(c, b); err != nil {
		return nil, err
	}
	doc := bson.Raw(b)
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	if n, _ := doc.Lookup("ok").AsInt64OK(); n != 1 {
		code, _ := doc.Lookup("code").AsInt64OK()
		text, _ := doc.Lookup("errmsg").StringValueOK()
		return nil, &mongoError{int(code), text}
	}
	return doc, nil
}

func openMongo(ctx context.Context, w dbWay) (*mongoConn, func(), error) {
	conn, err := w.d.DialContext(ctx, "", "")
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, dockerReadTime)
	defer cancel()
	c := &mongoConn{Conn: conn}
	source := first(w.login.Source, "admin")
	hello := bson.D{{Key: "isMaster", Value: 1}, {Key: "client", Value: bson.D{ // every version knows this name for it
		{Key: "application", Value: bson.D{{Key: "name", Value: "iwos (read only)"}}},
		{Key: "driver", Value: bson.D{{Key: "name", Value: "iwos"}, {Key: "version", Value: "1"}}},
		{Key: "os", Value: bson.D{{Key: "type", Value: "Linux"}}}}}}
	if w.login.User != "" {
		hello = append(hello, bson.E{Key: "saslSupportedMechs", Value: source + "." + w.login.User})
	}
	r, err := c.run(ctx, "admin", hello)
	if err == nil {
		n, _ := r.Lookup("maxWireVersion").AsInt64OK()
		c.newest = int(n)
		_, c.member = r.Lookup("setName").StringValueOK()
		if w.login.User != "" {
			err = c.login(ctx, source, w.login, strings.Contains(r.Lookup("saslSupportedMechs").String(), "SCRAM-SHA-256"))
		}
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return c, func() { conn.Close() }, nil
}

// login is SCRAM, RFC 5802. The password itself is never sent, and the server
// has to show that it knows the user too.
func (c *mongoConn) login(ctx context.Context, source string, l wire.DBLogin, sha2 bool) error {
	name, password, h := "SCRAM-SHA-256", l.Password, func() hash.Hash { return sha256.New() }
	if !sha2 {
		sum := md5.Sum([]byte(l.User + ":mongo:" + l.Password))
		name, password, h = "SCRAM-SHA-1", hex.EncodeToString(sum[:]), func() hash.Hash { return sha1.New() }
	}
	mac := func(key []byte, text string) []byte {
		m := hmac.New(h, key)
		m.Write([]byte(text))
		return m.Sum(nil)
	}
	raw := make([]byte, 24)
	_, _ = rand.Read(raw)
	nonce := base64.StdEncoding.EncodeToString(raw)
	hello := "n=" + strings.NewReplacer("=", "=3D", ",", "=2C").Replace(l.User) + ",r=" + nonce
	r, err := c.run(ctx, source, bson.D{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: name}, {Key: "payload", Value: bson.Binary{Data: []byte("n,," + hello)}}})
	if err != nil {
		return err
	}
	_, b, _ := r.Lookup("payload").BinaryOK()
	first, bad := string(b), errors.New("MongoDB's answer to the login makes no sense")
	part := map[string]string{}
	for p := range strings.SplitSeq(first, ",") {
		k, v, _ := strings.Cut(p, "=")
		part[k] = v
	}
	salt, err := base64.StdEncoding.DecodeString(part["s"])
	rounds, _ := strconv.Atoi(part["i"])
	if err != nil || rounds < 4096 || rounds > 1e6 || !strings.HasPrefix(part["r"], nonce) || part["r"] == nonce {
		return bad
	}
	salted, err := pbkdf2.Key(h, password, salt, rounds, h().Size())
	if err != nil {
		return err
	}
	last := "c=biws,r=" + part["r"]
	all := hello + "," + first + "," + last
	key := mac(salted, "Client Key")
	stored := h()
	stored.Write(key)
	proof := mac(stored.Sum(nil), all)
	subtle.XORBytes(proof, proof, key)
	conversation := r.Lookup("conversationId")
	payload := []byte(last + ",p=" + base64.StdEncoding.EncodeToString(proof))
	proven := false
	for range 3 {
		if r, err = c.run(ctx, source, bson.D{{Key: "saslContinue", Value: 1}, {Key: "conversationId", Value: conversation}, {Key: "payload", Value: bson.Binary{Data: payload}}}); err != nil {
			return err
		}
		if _, b, _ = r.Lookup("payload").BinaryOK(); !proven {
			if want := "v=" + base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), all)); subtle.ConstantTimeCompare(b, []byte(want)) != 1 {
				return bad
			}
			proven = true
		}
		if done, _ := r.Lookup("done").BooleanOK(); done {
			return nil
		}
		payload = []byte{}
	}
	return bad
}

// each goes through what a command with a cursor finds, until fn has enough.
func (c *mongoConn) each(ctx context.Context, db string, cmd bson.D, fn func(bson.Raw) bool) error {
	batch, about := "firstBatch", ""
	for {
		r, err := c.run(ctx, db, cmd)
		if err != nil {
			return err
		}
		cur, _ := r.Lookup("cursor").DocumentOK()
		id, _ := cur.Lookup("id").AsInt64OK()
		if about == "" {
			ns, _ := cur.Lookup("ns").StringValueOK()
			_, about, _ = strings.Cut(ns, ".")
		}
		docs, _ := cur.Lookup(batch).ArrayOK()
		l, err := docs.Values()
		if err != nil {
			return err
		}
		for _, v := range l {
			if d, ok := v.DocumentOK(); ok && !fn(d) {
				if id != 0 {
					_, _ = c.run(ctx, db, bson.D{{Key: "killCursors", Value: about}, {Key: "cursors", Value: bson.A{id}}})
				}
				return nil
			}
		}
		if id == 0 {
			return nil
		}
		batch, cmd = "nextBatch", bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: about}, {Key: "batchSize", Value: max(c.batch, 20)}}
	}
}

// names lists the databases that the login can see.
func (c *mongoConn) names(ctx context.Context, own *wire.DBLogin, s *wire.DockerDBServer) error {
	r, err := c.run(ctx, "admin", bson.D{{Key: "listDatabases", Value: 1}})
	if err != nil {
		return err
	}
	docs, _ := r.Lookup("databases").ArrayOK()
	l, err := docs.Values()
	if err != nil {
		return err
	}
	system := []wire.DockerDBName{}
	for _, v := range l {
		d, _ := v.DocumentOK()
		n, _ := d.Lookup("name").StringValueOK()
		size, _ := d.Lookup("sizeOnDisk").AsInt64OK()
		if n == "admin" || n == "config" || n == "local" { // its own, last
			system = append(system, wire.DockerDBName{Name: n, Bytes: size})
		} else if n != "" {
			s.Databases = append(s.Databases, wire.DockerDBName{Name: n, Bytes: size})
		}
	}
	if s.Databases = append(s.Databases, system...); len(s.Databases) == 0 && own != nil && own.Source != "" {
		s.Databases = append(s.Databases, wire.DockerDBName{Name: own.Source})
	}
	if len(s.Databases) == 0 { // every MongoDB has some, so they are only hidden
		return &mongoError{13, "it shows no database without a login that may read one"}
	}
	if r, err := c.run(ctx, "admin", bson.D{{Key: "buildInfo", Value: 1}}); err == nil {
		s.Version, _ = r.Lookup("version").StringValueOK()
	}
	return nil
}

func (c *mongoConn) collections(ctx context.Context, db string) ([]wire.DBTable, error) {
	var out []wire.DBTable
	list := func(cmd bson.D) error {
		out = []wire.DBTable{}
		return c.each(ctx, db, cmd, func(d bson.Raw) bool {
			n, _ := d.Lookup("name").StringValueOK()
			kind, _ := d.Lookup("type").StringValueOK()
			if !strings.HasPrefix(n, "system.") {
				out = append(out, wire.DBTable{Name: n, View: kind == "view"})
			}
			return len(out) < 1000
		})
	}
	err := list(bson.D{{Key: "listCollections", Value: 1}})
	var no *mongoError
	if errors.As(err, &no) && no.code == 13 { // a user that may only read some of them
		err = list(bson.D{{Key: "listCollections", Value: 1}, {Key: "nameOnly", Value: true}, {Key: "authorizedCollections", Value: true}})
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b wire.DBTable) int { return strings.Compare(a.Name, b.Name) })
	for i, end := 0, time.Now().Add(dockerReadTime/2); i < len(out) && time.Now().Before(end); i++ {
		if out[i].View {
			continue
		}
		if r, err := c.run(ctx, db, bson.D{{Key: "collStats", Value: out[i].Name}, {Key: "maxTimeMS", Value: 2000}}); err == nil {
			out[i].Rows, _ = r.Lookup("count").AsInt64OK()
			data, _ := r.Lookup("storageSize").AsInt64OK()
			index, _ := r.Lookup("totalIndexSize").AsInt64OK()
			out[i].Bytes = data + index
		} else if ctx.Err() != nil {
			return nil, err
		}
	}
	return out, nil
}

// mongoFilter reads a filter as people write it for MongoDB's own tools. Some
// operators run JavaScript on the server, and that isn't for looking around.
func mongoFilter(text string) (bson.D, error) {
	f := bson.D{}
	if strings.TrimSpace(text) == "" {
		return f, nil
	}
	if len(text) > 20000 {
		return nil, errors.New("the filter is too long")
	}
	if err := bson.UnmarshalExtJSON([]byte(text), false, &f); err != nil {
		return nil, errors.New(`write the filter as JSON with quotes around names, such as {"status": "paid"} or {"total": {"$gt": 100}}`)
	}
	return f, noScript(f)
}

func noScript(v any) error {
	switch x := v.(type) {
	case bson.D:
		for _, e := range x {
			if e.Key == "$where" || e.Key == "$function" || e.Key == "$accumulator" {
				return errors.New(e.Key + " runs JavaScript in the database, so it isn't run here")
			}
			if err := noScript(e.Value); err != nil {
				return err
			}
		}
	case bson.A:
		for _, e := range x {
			if err := noScript(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// mongoFind matches a field with what somebody typed: a part of a text, or the
// whole of anything else.
func mongoFind(field, text string) bson.D {
	is := func(v any) bson.D { return bson.D{{Key: field, Value: v}} }
	any := bson.A{is(bson.Regex{Pattern: quoteRegex(text), Options: "i"})}
	t := strings.TrimSpace(text)
	if id, err := bson.ObjectIDFromHex(t); err == nil {
		any = append(any, is(id))
	}
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		any = append(any, is(n))
	} else if n, err := strconv.ParseFloat(t, 64); err == nil {
		any = append(any, is(n))
	}
	if t == "true" || t == "false" {
		any = append(any, is(t == "true"))
	}
	if day, err := time.Parse(time.DateOnly, t); err == nil {
		any = append(any, is(bson.D{{Key: "$gte", Value: day}, {Key: "$lt", Value: day.AddDate(0, 0, 1)}}))
	} else if at, err := time.Parse(time.RFC3339, t); err == nil {
		any = append(any, is(at))
	}
	return bson.D{{Key: "$or", Value: any}}
}

func quoteRegex(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\.+*?()|[]{}^$#-/`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// page is one page of a collection. Documents needn't look alike, so the
// columns are the fields that these ones have.
func (c *mongoConn) page(ctx context.Context, db string, q wire.DBRows) (*wire.DBResult, error) {
	const page = wire.MaxRows / 4
	if q.Table == "" || strings.ContainsAny(q.Table, "$\x00") || q.Offset < 0 || strings.HasPrefix(q.Sort, "$") || strings.HasPrefix(q.Column, "$") {
		return nil, errors.New("pick a collection and a field")
	}
	filter, err := mongoFilter(q.Filter)
	if err != nil {
		return nil, err
	}
	if q.Column != "" && q.Find != "" {
		filter = bson.D{{Key: "$and", Value: bson.A{filter, mongoFind(q.Column, q.Find)}}}
	}
	kind := ""
	if err := c.each(ctx, db, bson.D{{Key: "listCollections", Value: 1}, {Key: "nameOnly", Value: true}, {Key: "authorizedCollections", Value: true}}, func(d bson.Raw) bool {
		if n, _ := d.Lookup("name").StringValueOK(); n == q.Table {
			kind, _ = d.Lookup("type").StringValueOK()
		}
		return kind == ""
	}); err != nil {
		return nil, err
	}
	if kind == "" {
		return nil, errors.New("that collection isn't there any more")
	}
	cmd := bson.D{{Key: "find", Value: q.Table}, {Key: "filter", Value: filter}, {Key: "skip", Value: q.Offset}, {Key: "limit", Value: page + 1},
		{Key: "batchSize", Value: 20}, {Key: "maxTimeMS", Value: dockerReadTime.Milliseconds()}}
	switch {
	case q.Sort != "" && q.Desc: // only by this field, so that its index can be used
		cmd = append(cmd, bson.E{Key: "sort", Value: bson.D{{Key: q.Sort, Value: -1}}})
	case q.Sort != "":
		cmd = append(cmd, bson.E{Key: "sort", Value: bson.D{{Key: q.Sort, Value: 1}}})
	case kind == "collection": // the others have no index for it
		cmd = append(cmd, bson.E{Key: "sort", Value: bson.D{{Key: "_id", Value: 1}}})
	}
	if c.newest >= 9 { // from 4.4; big sorts would go to the server's disk
		cmd = append(cmd, bson.E{Key: "allowDiskUse", Value: false})
	}
	start := time.Now()
	out := &wire.DBResult{Rows: [][]*string{}}
	var docs []bson.Raw
	size := 0
	if err := c.each(ctx, db, cmd, func(d bson.Raw) bool {
		if len(docs) == page || size > mongoShownMost {
			out.More = true
			return false
		}
		docs, size = append(docs, d), size+len(d)
		return true
	}); err != nil {
		return nil, err
	}
	at, types, rest := map[string]int{}, []map[string]bool{}, false
	for _, d := range docs {
		row := make([]*string, len(out.Columns))
		es, err := d.Elements()
		if err != nil {
			return nil, err
		}
		more := []string{}
		for _, e := range es {
			i, ok := at[e.Key()]
			if !ok && len(out.Columns) < mongoFields {
				i, ok = len(out.Columns), true
				at[e.Key()] = i
				out.Columns, types = append(out.Columns, e.Key()), append(types, map[string]bool{})
			}
			if !ok {
				more = append(more, e.Key())
				continue
			}
			for len(row) <= i {
				row = append(row, nil)
			}
			s := mongoCell(e.Value())
			row[i], types[i][e.Value().Type.String()] = &s, true
		}
		if len(more) > 0 {
			rest = true
			for len(row) < mongoFields {
				row = append(row, nil)
			}
			s := cell([]byte(strings.Join(more, ", ")))
			row = append(row, &s)
		}
		out.Rows = append(out.Rows, row)
	}
	for i, n := range out.Columns {
		has := 0
		for _, r := range out.Rows {
			if i < len(r) && r[i] != nil {
				has++
			}
		}
		l := []string{}
		for t := range types[i] {
			l = append(l, t)
		}
		slices.Sort(l)
		out.Schema = append(out.Schema, wire.DBColumn{Name: n, Type: strings.Join(l, ", "), Null: has < len(out.Rows), Key: n == "_id"})
	}
	if rest {
		out.Columns = append(out.Columns, "other fields")
	}
	for i := range out.Rows {
		for len(out.Rows[i]) < len(out.Columns) {
			out.Rows[i] = append(out.Rows[i], nil)
		}
	}
	out.Ms = time.Since(start).Milliseconds()
	return out, nil
}

// mongoCell shows a value plainly, and what has parts as the JSON that a
// filter takes.
func mongoCell(v bson.RawValue) string {
	switch v.Type {
	case bson.TypeString:
		return cell([]byte(v.StringValue()))
	case bson.TypeObjectID:
		return v.ObjectID().Hex()
	case bson.TypeDateTime:
		return v.Time().UTC().Format("2006-01-02T15:04:05.999Z")
	case bson.TypeDouble:
		return strconv.FormatFloat(v.Double(), 'g', -1, 64)
	case bson.TypeDecimal128:
		return v.Decimal128().String()
	case bson.TypeNull:
		return "null"
	case bson.TypeBinary:
		kind, b := v.Binary()
		if kind == bson.TypeBinaryUUID && len(b) == 16 {
			return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
		}
		if len(b) > 64 {
			return "0x" + hex.EncodeToString(b[:64]) + "…"
		}
		return "0x" + hex.EncodeToString(b)
	}
	if len(v.Value) > 1<<20 {
		return fmt.Sprintf("(%s of %d MB)", v.Type, len(v.Value)>>20)
	}
	// JSON only comes out of whole documents.
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return "(" + v.Type.String() + ")"
	}
	b = bytes.TrimSuffix(bytes.TrimPrefix(bytes.TrimSpace(b), []byte(`{"v":`)), []byte("}"))
	return cell(b)
}
