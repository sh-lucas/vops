//go:build plothole

// The store's writes as plothole entrypoints (they need a context and a *sql.DB it controls). Never in the binary: `just plothole` compiles with this tag.
package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"errors"
	"time"

	"github.com/sh-lucas/vops/internal/store/queries"
)

func init() { pbkdf2Iter = 1 }

// Wrap is a DB over a database that already has the schema.
func Wrap(db *sql.DB) *DB {
	block, _ := aes.NewCipher(make([]byte, 32))
	gcm, _ := cipher.NewGCM(block)
	return &DB{sql: db, q: queries.New(db), gcm: gcm, macKey: make([]byte, 32)}
}

// PlotholeSeed starts where `vops install` leaves the host: one admin.
func PlotholeSeed(db *sql.DB) error {
	return Wrap(db).PutUser(User{Name: "admin", Role: Admin}, "admin password 1")
}

func PutAdmin(ctx context.Context, db *sql.DB, name, password string) error {
	return Wrap(db).PutUser(User{Name: name, Role: Admin}, password)
}

func PutDeployer(ctx context.Context, db *sql.DB, name, token string, global bool, repo string) error {
	return Wrap(db).PutUser(User{Name: name, Role: Deployer, Global: global, Repos: []string{repo}}, token)
}

func RemoveUser(ctx context.Context, db *sql.DB, name string) error { return Wrap(db).DeleteUser(name) }

func Login(ctx context.Context, db *sql.DB, name, password string) error {
	d := Wrap(db)
	if u, ok := d.CheckUser(name, password); !ok || u.Role != Admin {
		return errors.New("wrong user or password")
	}
	_, err := d.NewSession(name, time.Hour)
	return err
}

func Subscribe(ctx context.Context, db *sql.DB, user, endpoint string) error {
	return Wrap(db).PutSubscription(Subscription{User: user, Endpoint: endpoint, P256dh: "k", Auth: "a"})
}

func Toggle(ctx context.Context, db *sql.DB, user, kind string, on bool) error {
	return Wrap(db).SetPref(user, kind, on)
}

// Push is a registry push to a gated project: the release it replaces is superseded.
func Push(ctx context.Context, db *sql.DB, digest string) error {
	d := Wrap(db)
	pending, err := d.PendingReleases()
	if err != nil {
		return err
	}
	if len(pending) > 0 && pending[0].Digest == digest {
		return errors.New("already waiting")
	}
	_, err = d.AddRelease(Release{Project: "shop", Repo: "shop/web", Tag: "latest", Digest: digest, Mode: "manual", PushedBy: "ci"}, "a newer push")
	return err
}

func decide(db *sql.DB, id int64, status string) error {
	ok, err := Wrap(db).DecideRelease(id, status, "admin", "")
	if err == nil && !ok {
		err = errors.New("not pending anymore")
	}
	return err
}

func Approve(ctx context.Context, db *sql.DB, releaseID int64) error {
	return decide(db, releaseID, "approved")
}
func Reject(ctx context.Context, db *sql.DB, releaseID int64) error {
	return decide(db, releaseID, "rejected")
}
func Fail(ctx context.Context, db *sql.DB, releaseID int64) error {
	return Wrap(db).FailRelease(releaseID, "not ready")
}

func Schedule(ctx context.Context, db *sql.DB, releaseID int64, at time.Time) error {
	ok, err := Wrap(db).ScheduleRelease(releaseID, at.Unix(), "admin")
	if err == nil && !ok {
		err = errors.New("not pending anymore")
	}
	return err
}
