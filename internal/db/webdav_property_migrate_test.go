package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestMigrateWebDAVPropertiesLegacyIndex(t *testing.T) {
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "dav.db")), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{TablePrefix: "custom_"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	previous := db
	db = database
	t.Cleanup(func() { db = previous })
	for _, sql := range []string{
		`CREATE TABLE custom_web_dav_properties (id integer primary key autoincrement, path text, namespace text, name text, lang text, inner_xml blob)`,
		`CREATE UNIQUE INDEX idx_webdav_property ON custom_web_dav_properties (path, namespace, name)`,
	} {
		if err := database.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	resource := "/" + strings.Repeat("收藏/", 400) + "notes.txt"
	if err := database.Exec(`INSERT INTO custom_web_dav_properties (path, namespace, name, lang, inner_xml) VALUES (?, ?, ?, ?, ?)`, resource, "urn:notes", "note", "en", []byte("saved")).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateWebDAVProperties(); err != nil {
			t.Fatal(err)
		}
		if err := database.AutoMigrate(&model.WebDAVProperty{}); err != nil {
			t.Fatal(err)
		}
	}
	var row model.WebDAVProperty
	if err := database.First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Path != resource || row.Namespace != "urn:notes" || row.Name != "note" || row.Lang != "en" || string(row.InnerXML) != "saved" || row.KeyHash == "" {
		t.Fatalf("migrated property = %+v", row)
	}
	indexes, err := database.Migrator().GetIndexes(&model.WebDAVProperty{})
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range indexes {
		if index.Name() == "idx_webdav_property" {
			unique, _ := index.Unique()
			if !unique || len(index.Columns()) != 1 || index.Columns()[0] != "key_hash" {
				t.Fatalf("property index = %v, unique=%v", index.Columns(), unique)
			}
			return
		}
	}
	t.Fatal("property key index not found")
}
