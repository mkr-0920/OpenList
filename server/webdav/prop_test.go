package webdav

import (
	"context"
	"encoding/xml"
	"errors"
	"path/filepath"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestDeadPropsTransactionCancellation(t *testing.T) {
	dir := t.TempDir()
	previousConfig := conf.Conf
	conf.Conf = conf.DefaultConfig(dir)
	t.Cleanup(func() { conf.Conf = previousConfig })
	database, err := gorm.Open(sqlite.Open(filepath.Join(dir, "dav.db")+"?_txlock=immediate"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	db.Init(database)

	set := func(tx *gorm.DB, resource, value string) error {
		return tx.Create(&model.WebDAVProperty{Path: resource, Namespace: "urn:notes", Name: "note", InnerXML: []byte(value)}).Error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = withDeadPropsTransaction(ctx, func(tx *gorm.DB) error {
		if err := set(tx, "/canceled", "discard"); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("transaction error = %v, want context.Canceled", err)
	}
	ctx = context.Background()
	if err := withDeadPropsTransaction(ctx, func(tx *gorm.DB) error {
		return set(tx, "/committed", "keep")
	}); err != nil {
		t.Fatalf("next transaction on the same connection: %v", err)
	}
	if props, err := getDeadProps(ctx, "/canceled"); err != nil || len(props) != 0 {
		t.Fatalf("rolled-back properties = %v, err = %v", props, err)
	}
	props, err := getDeadProps(ctx, "/committed")
	if got := string(props[xml.Name{Space: "urn:notes", Local: "note"}].InnerXML); err != nil || got != "keep" {
		t.Fatalf("committed property = %q, err = %v", got, err)
	}
}
