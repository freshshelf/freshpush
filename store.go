package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// The daemon owns one SQLite database. A single connection serializes short
// state transitions. Provider I/O always runs outside these transactions.
const schema = `
CREATE TABLE IF NOT EXISTS meta(name TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS invites(
 id TEXT PRIMARY KEY, digest TEXT UNIQUE NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS families(
 id TEXT PRIMARY KEY, digest TEXT UNIQUE NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
 quota INTEGER NOT NULL DEFAULT 10 CHECK(quota BETWEEN 1 AND 10));
CREATE TABLE IF NOT EXISTS devices(
 family TEXT NOT NULL REFERENCES families(id), id TEXT NOT NULL, version INTEGER NOT NULL,
 fingerprint TEXT NOT NULL, ciphertext BLOB NOT NULL, consent INTEGER NOT NULL,
 created INTEGER NOT NULL, verified INTEGER NOT NULL DEFAULT 0,
 challenge TEXT UNIQUE, proof TEXT, expires INTEGER, attempts INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(family,id));
CREATE UNIQUE INDEX IF NOT EXISTS token_owner ON devices(fingerprint) WHERE verified>0;
CREATE TABLE IF NOT EXISTS operations(
 family TEXT NOT NULL, key TEXT NOT NULL, signature TEXT NOT NULL, created INTEGER NOT NULL,
 code INTEGER NOT NULL, result BLOB NOT NULL, PRIMARY KEY(family,key));
CREATE TABLE IF NOT EXISTS requests(
 family TEXT NOT NULL, id TEXT NOT NULL, kind TEXT NOT NULL, day TEXT NOT NULL,
 created INTEGER NOT NULL, PRIMARY KEY(family,id));
CREATE UNIQUE INDEX IF NOT EXISTS daily ON requests(family,day) WHERE kind='expiry_reminder';
CREATE TABLE IF NOT EXISTS deliveries(
 family TEXT NOT NULL, request TEXT NOT NULL, device TEXT NOT NULL, version INTEGER NOT NULL,
 result TEXT NOT NULL DEFAULT 'queued', PRIMARY KEY(family,request,device),
 FOREIGN KEY(family,request) REFERENCES requests(family,id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS limits(bucket TEXT NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS recent ON limits(bucket,created);
CREATE TABLE IF NOT EXISTS audit(
 at INTEGER NOT NULL, action TEXT NOT NULL, family TEXT NOT NULL, target TEXT NOT NULL);
`

type provider interface {
	Send(context.Context, string, string, string, bool) string
}

type service struct {
	db                     *sql.DB
	key                    []byte
	aead                   cipher.AEAD
	verification, reminder provider
	now                    func() time.Time
	adminDigest            string
	approved               bool
}

func openStore(path string, key []byte) (*service, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	derive := func(label string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte("FreshPush/v1/" + label))
		return mac.Sum(nil)
	}
	s := &service{db: db, key: derive("authentication"), now: time.Now}
	block, err := aes.NewCipher(derive("encryption"))
	if err == nil {
		s.aead, err = cipher.NewGCM(block)
	}
	if err == nil {
		_, err = db.Exec("PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA secure_delete=ON; PRAGMA synchronous=FULL;")
	}
	if err == nil {
		err = s.migrate()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *service) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 1 {
		return errors.New("database newer than this service")
	}
	if version == 0 {
		if _, err = tx.Exec(schema); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO meta VALUES('key',?)", s.hash("database", "v1")); err != nil {
			return err
		}
		if _, err = tx.Exec("PRAGMA user_version=1"); err != nil {
			return err
		}
	}
	var expected string
	if err = tx.QueryRow("SELECT value FROM meta WHERE name='key'").Scan(&expected); err != nil {
		return err
	}
	if expected != s.hash("database", "v1") {
		return errors.New("database key mismatch")
	}
	// No raw payloads retained. An interrupted queued target never left the
	// daemon. A target already handed to the network must never be replayed.
	if _, err = tx.Exec(`UPDATE deliveries SET result=CASE result WHEN 'sending' THEN 'unknown' ELSE 'interrupted' END WHERE result IN ('queued','sending')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *service) cleanup() error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM devices WHERE verified=0 AND expires<=?",
		"DELETE FROM invites WHERE expires<=?",
		"DELETE FROM limits WHERE created<?-86400",
		"DELETE FROM operations WHERE created<?-2592000",
		"DELETE FROM requests WHERE created<?-2592000",
		"DELETE FROM audit WHERE at<?-2592000",
	} {
		if _, err = tx.Exec(q, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func randomID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *service) hash(scope, value string) string {
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "FreshPush/v1/%s\x00%s", scope, value)
	return hex.EncodeToString(mac.Sum(nil))
}
func (s *service) seal(token string, aad []byte) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, []byte(token), aad)
}
func (s *service) unseal(data, aad []byte) (string, error) {
	size := s.aead.NonceSize()
	if len(data) < size {
		return "", errors.New("invalid ciphertext")
	}
	raw, err := s.aead.Open(nil, data[:size], data[size:], aad)
	return string(raw), err
}
func bindingKey(family, id string, version int64) []byte {
	return []byte(fmt.Sprintf("%s/%s/%d", family, id, version))
}
