package models

import (
	"strings"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func dryRunDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(mysql.New(mysql.Config{DSN: "u:p@tcp(127.0.0.1:1)/x", SkipInitializeWithVersion: true}), &gorm.Config{
		DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func loadedPost() *PostModel {
	oldCat := "old-cat"
	p := &PostModel{CategoryID: &oldCat, Category: &CategoryModel{Name: "Old", Slug: "old"}}
	p.ID, p.Title, p.Text, p.Slug = "p1", "title", "text", "slug"
	p.Category.ID = oldCat
	return p
}

func postCurrent(p *PostModel) map[string]interface{} {
	return map[string]interface{}{"title": p.Title, "text": p.Text, "slug": p.Slug, "summary": p.Summary}
}

func TestUpdateOmitsBookkeepingKeepsModified(t *testing.T) {
	p := loadedPost()
	updates := map[string]interface{}{"pin": true, "is_published": true, "category_id": "new-cat", "title": "title"}
	edited := ContentEdited(updates, postCurrent(p))
	if edited {
		t.Fatal("pin/publish/category changes (and an unchanged title) must not count as an edit")
	}
	stmt := dryRunDB(t).Model(p).Omit(UpdateOmits(edited)...).Updates(updates).Statement
	sql := stmt.SQL.String()
	if strings.Contains(sql, "updated_at") {
		t.Fatalf("bookkeeping update must not touch updated_at: %s", sql)
	}
	found := false
	for _, v := range stmt.Vars {
		if v == "old-cat" {
			t.Fatalf("preloaded category was written back over the new category_id: %s %v", sql, stmt.Vars)
		}
		found = found || v == "new-cat"
	}
	if !found {
		t.Fatalf("new category_id missing: %s %v", sql, stmt.Vars)
	}
}

func TestUpdateOmitsContentEditMovesModified(t *testing.T) {
	p := loadedPost()
	updates := map[string]interface{}{"text": "new text", "pin": true}
	edited := ContentEdited(updates, postCurrent(p))
	if !edited {
		t.Fatal("a text change is an edit")
	}
	sql := dryRunDB(t).Model(p).Omit(UpdateOmits(edited)...).Updates(updates).Statement.SQL.String()
	if !strings.Contains(sql, "updated_at") {
		t.Fatalf("content edit must set updated_at: %s", sql)
	}
}

func TestApplyUpdatesSkipsEmptyMap(t *testing.T) {
	tx := dryRunDB(t).Model(&ProjectModel{Base: Base{ID: "p1"}})
	if err := ApplyUpdates(tx, map[string]interface{}{}); err != nil {
		t.Fatal(err)
	}
	if sql := tx.Statement.SQL.String(); sql != "" {
		t.Fatalf("empty update must not run SQL, got %s", sql)
	}
}
