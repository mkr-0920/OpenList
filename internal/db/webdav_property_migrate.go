package db

import (
	"database/sql"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"gorm.io/gorm"
)

// migrateWebDAVProperties prepares existing dead properties for the exact
// hash-based unique index used by WebDAVProperty.
func migrateWebDAVProperties() error {
	table, err := webdavPropertiesTable()
	if err != nil {
		return err
	}
	m := db.Migrator()
	if !m.HasTable(table) {
		return nil
	}

	const indexName = "idx_webdav_property"
	legacyIndex := m.HasIndex(table, indexName)
	if legacyIndex {
		indexes, err := m.GetIndexes(&model.WebDAVProperty{})
		if err != nil {
			return err
		}
		for _, index := range indexes {
			unique, _ := index.Unique()
			columns := index.Columns()
			if index.Name() == indexName && unique && len(columns) == 1 && columns[0] == "key_hash" {
				return nil
			}
		}
	}

	if !m.HasColumn(table, "key_hash") {
		if err := m.AddColumn(&model.WebDAVProperty{}, "KeyHash"); err != nil {
			return err
		}
	}

	var rows []struct {
		ID        uint
		Path      string
		Namespace string
		Name      string
		KeyHash   sql.NullString
	}
	if err := db.Model(&model.WebDAVProperty{}).Select("id, path, namespace, name, key_hash").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		hash := model.HashWebDAVPropertyKey(row.Path, row.Namespace, row.Name)
		if row.KeyHash.Valid && row.KeyHash.String == hash {
			continue
		}
		if err := db.Model(&model.WebDAVProperty{}).Where("id = ?", row.ID).UpdateColumn("key_hash", hash).Error; err != nil {
			return err
		}
	}

	if legacyIndex {
		return m.DropIndex(table, indexName)
	}
	return nil
}

func webdavPropertiesTable() (string, error) {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(&model.WebDAVProperty{}); err != nil {
		return "", err
	}
	return stmt.Schema.Table, nil
}
