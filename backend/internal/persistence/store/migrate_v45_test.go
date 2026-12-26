package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/morehao/ark-mate/internal/infra/attachmentstore"
	"github.com/morehao/ark-mate/internal/infra/dbclient"
)

// legacyFilestoreV45DDL 是 golib v1.41.2 filestore 的旧 schema（v45 之前的本仓形态）。
// 手写**历史字面量**（与 migrate_v15_test.go 的夹具同一纪律）：它是"当时那一版"的
// core_file / core_file_upload，不是今天的实体。
var legacyFilestoreV45DDL = []string{
	"CREATE TABLE `core_file` (`id` varchar(36),`created_at` datetime NOT NULL,`updated_at` datetime NOT NULL,`app_id` varchar(64) NOT NULL DEFAULT \"\",`content_hash` varchar(64) NOT NULL DEFAULT \"\",`size` integer NOT NULL DEFAULT 0,`storage_uri` varchar(512) NOT NULL DEFAULT \"\",PRIMARY KEY (`id`))",
	"CREATE UNIQUE INDEX `uk_app_app_hash` ON `core_file`(`app_id`,`content_hash`)",
	"CREATE TABLE `core_file_upload` (`id` varchar(36),`created_at` datetime,`updated_at` datetime,`deleted_at` datetime,`app_id` varchar(64) NOT NULL DEFAULT \"\",`file_id` varchar(36) NOT NULL DEFAULT \"\",`upload_id` varchar(128) NOT NULL DEFAULT \"\",`name` varchar(256) NOT NULL DEFAULT \"\",`mime_type` varchar(128) NOT NULL DEFAULT \"\",`status` varchar(32) NOT NULL DEFAULT \"uploading\",`scene` varchar(64) NOT NULL DEFAULT \"\",PRIMARY KEY (`id`))",
	"CREATE INDEX `idx_core_file_upload_deleted_at` ON `core_file_upload`(`deleted_at`)",
	"CREATE INDEX `idx_core_file_upload_file_id` ON `core_file_upload`(`file_id`)",
	"CREATE INDEX `idx_core_file_upload_upload_id` ON `core_file_upload`(`upload_id`)",
	"CREATE INDEX `idx_core_file_upload_status` ON `core_file_upload`(`status`)",
	"CREATE INDEX `idx_core_file_upload_scene` ON `core_file_upload`(`scene`)",
}

// seedLegacyFilestoreV45 造一个停在 v44 的库 + 旧 filestore schema（核心附件数据两行：
// 一条物理内容 core_file、一条上传记录 core_file_upload），用于验证 v45 的改名。
func seedLegacyFilestoreV45(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v44.db")
	db, err := dbclient.Open(path)
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	raw := New(db)
	raw.path = path
	t.Cleanup(func() { _ = raw.Close() })
	migrateUpTo(t, raw, 44)

	for _, stmt := range legacyFilestoreV45DDL {
		if err := raw.db.Exec(stmt).Error; err != nil {
			t.Fatalf("建旧 filestore schema: %v (%s)", err, stmt)
		}
	}
	if err := raw.db.Exec(`INSERT INTO core_file (id, created_at, updated_at, app_id, content_hash, size, storage_uri)
		VALUES ('blob_1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '', 'hash1', 3, 'file:///b/k')`).Error; err != nil {
		t.Fatalf("插 core_file 行: %v", err)
	}
	if err := raw.db.Exec(`INSERT INTO core_file_upload (id, created_at, updated_at, deleted_at, app_id, file_id, upload_id, name, mime_type, status, scene)
		VALUES ('file_1', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', NULL, '', 'blob_1', '', 'a.png', 'image/png', 'completed', '')`).Error; err != nil {
		t.Fatalf("插 core_file_upload 行: %v", err)
	}
	return raw
}

// TestMigrationV45RenamesFilestoreTables：旧库（v44 + 旧 filestore schema）升级到 v45 后
// 表/列/索引已改成 golib v1.43.5 的形态，旧数据逐行保留（改名不丢行）。
func TestMigrationV45RenamesFilestoreTables(t *testing.T) {
	ctx := context.Background()
	raw := seedLegacyFilestoreV45(t)

	if err := raw.Migrate(ctx); err != nil {
		t.Fatalf("v44 → v45 Migrate: %v", err)
	}
	if v, _ := raw.SchemaVersion(ctx); v < 45 {
		t.Fatalf("升级后 schema 版本应 ≥ 45，got %d", v)
	}

	// 旧表名消失，新表名在（core_file_upload → core_file，core_file → core_file_blob）。
	var n int
	if err := raw.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='core_file_upload'`).Row().Scan(&n); err != nil || n != 0 {
		t.Fatalf("旧表 core_file_upload 不应再存在：n=%d err=%v", n, err)
	}
	for _, tbl := range []string{"core_file", "core_file_blob"} {
		if err := raw.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Row().Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s 表应存在：n=%d err=%v", tbl, n, err)
		}
	}

	// 新列在、旧列不在。
	if !hasColumn(t, raw, "core_file", "blob_id") || !hasColumn(t, raw, "core_file", "multipart_upload_id") {
		t.Fatal("core_file 应有 blob_id / multipart_upload_id 列")
	}
	if hasColumn(t, raw, "core_file", "file_id") || hasColumn(t, raw, "core_file", "upload_id") {
		t.Fatal("core_file 不应再有 file_id / upload_id 列")
	}

	// 数据逐行保留：core_file 行的 blob_id 仍指 core_file_blob 的同一 id。
	var blobID, name string
	if err := raw.db.Raw(`SELECT blob_id, name FROM core_file WHERE id='file_1'`).Row().Scan(&blobID, &name); err != nil {
		t.Fatalf("读改名后的 core_file 行: %v", err)
	}
	if blobID != "blob_1" || name != "a.png" {
		t.Fatalf("改名后 core_file 行应保留 blob_id/name，got %q/%q", blobID, name)
	}
	var uri string
	if err := raw.db.Raw(`SELECT storage_uri FROM core_file_blob WHERE id='blob_1'`).Row().Scan(&uri); err != nil || uri != "file:///b/k" {
		t.Fatalf("core_file_blob 行应保留 storage_uri，got %q err=%v", uri, err)
	}

	// 索引：旧名消失、新名在（SQLite 没有 ALTER INDEX RENAME → DROP+CREATE）。
	wantIdx := []string{
		"uk_app_content_hash", "idx_core_file_deleted_at", "idx_core_file_blob_id",
		"idx_core_file_multipart_upload_id", "idx_core_file_status", "idx_core_file_scene",
	}
	for _, idx := range wantIdx {
		if err := raw.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Row().Scan(&n); err != nil || n != 1 {
			t.Fatalf("新索引 %s 应存在：n=%d err=%v", idx, n, err)
		}
	}
	oldIdx := []string{
		"uk_app_app_hash", "idx_core_file_upload_deleted_at", "idx_core_file_upload_file_id",
		"idx_core_file_upload_upload_id", "idx_core_file_upload_status", "idx_core_file_upload_scene",
	}
	for _, idx := range oldIdx {
		if err := raw.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Row().Scan(&n); err != nil || n != 0 {
			t.Fatalf("旧索引 %s 不应再存在：n=%d err=%v", idx, n, err)
		}
	}

	// 改名之后新的 filestore.Migrate 必须放行（旧表还在时它报 legacy or mixed schema）。
	if err := attachmentstore.Migrate(raw.DB()); err != nil {
		t.Fatalf("v45 之后 filestore.Migrate 应成功: %v", err)
	}

	// 幂等：再跑一次 Migrate 不改任何东西。
	if err := raw.Migrate(ctx); err != nil {
		t.Fatalf("重复 Migrate: %v", err)
	}
}

// TestMigrationV45FreshDBNoop：新库（无 filestore 表）跑完整迁移不应被 v45 的 ALTER 打红。
func TestMigrationV45FreshDBNoop(t *testing.T) {
	s := openTestDB(t)
	if v, err := s.SchemaVersion(context.Background()); err != nil || v < 45 {
		t.Fatalf("新库应迁到 ≥ v45，got %d (err=%v)", v, err)
	}
}
