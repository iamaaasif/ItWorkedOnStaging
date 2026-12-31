package panel

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

//go:embed schema2.sql
var schema2 string

//go:embed schema3.sql
var schema3 string

//go:embed schema4.sql
var schema4 string

//go:embed schema5.sql
var schema5 string

//go:embed schema6.sql
var schema6 string

//go:embed schema7.sql
var schema7 string

//go:embed schema9.sql
var schema9 string

//go:embed schema8.sql
var schema8 string

// migrations run in order, once each. Only ever append.
var migrations = []string{schema, schema2, schema3, schema4, schema5, schema6, schema7, schema8, schema9}

func openDB(file string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+file+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return nil, err
	}
	if v > len(migrations) {
		return nil, fmt.Errorf("the database was made by a newer version of the panel")
	}
	for ; v < len(migrations); v++ {
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec(migrations[v]); err == nil {
			_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", v+1))
		}
		if err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("migration %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return db, nil
}

// vault encrypts secrets at rest. A random data key does the encrypting; it is
// itself stored encrypted by the master key, which lives outside the database.
type vault struct{ aead cipher.AEAD }

func newAEAD(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func seal(a cipher.AEAD, plain, context []byte) []byte {
	nonce := random(a.NonceSize())
	return a.Seal(nonce, nonce, plain, context)
}

func unseal(a cipher.AEAD, box, context []byte) ([]byte, error) {
	if len(box) < a.NonceSize() {
		return nil, errors.New("damaged secret")
	}
	return a.Open(nil, box[:a.NonceSize()], box[a.NonceSize():], context)
}

func masterKeyFile(dir string) string {
	if f := os.Getenv("IWOS_MASTER_KEY_FILE"); f != "" {
		return f
	}
	return filepath.Join(dir, "master.key")
}

func openVault(db *sql.DB, dir string) (*vault, error) {
	file := masterKeyFile(dir)
	var wrapped []byte
	err := db.QueryRow("SELECT value FROM settings WHERE key='data_key'").Scan(&wrapped)
	fresh := errors.Is(err, sql.ErrNoRows)
	if err != nil && !fresh {
		return nil, err
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) && fresh {
		b = []byte(hex.EncodeToString(random(32)) + "\n")
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	master, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(master) != 32 {
		return nil, fmt.Errorf("%s must hold 64 hex characters", file)
	}
	ma, err := newAEAD(master)
	if err != nil {
		return nil, err
	}
	var key []byte
	if fresh {
		key = random(32)
		if _, err := db.Exec("INSERT INTO settings(key,value) VALUES('data_key',?)", seal(ma, key, []byte("data_key"))); err != nil {
			return nil, err
		}
	} else if key, err = unseal(ma, wrapped, []byte("data_key")); err != nil {
		return nil, errors.New("the master key doesn't fit this database")
	}
	a, err := newAEAD(key)
	return &vault{a}, err
}

// The purpose is bound to the ciphertext, so a value copied to another row
// can't be read there.
func (v *vault) seal(plain, purpose string) []byte {
	return seal(v.aead, []byte(plain), []byte(purpose))
}
func (v *vault) open(box []byte, purpose string) (string, error) {
	b, err := unseal(v.aead, box, []byte(purpose))
	return string(b), err
}

func (p *Panel) setSecret(ctx context.Context, key, value string) error {
	_, err := p.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, p.vault.seal(value, "setting:"+key))
	return err
}

func (p *Panel) secret(ctx context.Context, key string) (string, error) {
	var box []byte
	err := p.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&box)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return p.vault.open(box, "setting:"+key)
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func now() int64 { return time.Now().Unix() }

// rows collects a query into a slice. It never returns nil, so JSON gets [].
func rows[T any](ctx context.Context, db *sql.DB, scan func(*sql.Rows, *T) error, q string, args ...any) ([]T, error) {
	r, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := []T{}
	for r.Next() {
		var v T
		if err := scan(r, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, r.Err()
}
