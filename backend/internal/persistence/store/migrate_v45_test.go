package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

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
// 一条物理内容 core_file、一条上传记录 core_file_upload），并在默认附件目录
// `<库所在目录>/attachments` 写入对应对象字节，供后续 v45→v46 全链路迁移回读。
func seedLegacyFilestoreV45(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "v44.db")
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
	content := []byte("hello v45")
	sum := sha256.Sum256(content)
	uri, _, _ := writeLocalBlobForStoreTest(t, filepath.Join(dir, "attachments"), "files/aa/blob1", content)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := raw.db.Exec(`INSERT INTO core_file (id, created_at, updated_at, app_id, content_hash, size, storage_uri)
		VALUES ('blob_1', ?, ?, '', ?, ?, ?)`, t0, t0, hex.EncodeToString(sum[:]), len(content), uri).Error; err != nil {
		t.Fatalf("插 core_file 行: %v", err)
	}
	if err := raw.db.Exec(`INSERT INTO core_file_upload (id, created_at, updated_at, deleted_at, app_id, file_id, upload_id, name, mime_type, status, scene)
		VALUES ('file_1', ?, ?, NULL, '', 'blob_1', '', 'a.png', 'image/png', 'completed', '')`, t0, t0).Error; err != nil {
		t.Fatalf("插 core_file_upload 行: %v", err)
	}
	return raw
}

// TestMigrationV45RenamesFilestoreTables：旧库（v44 + 旧 filestore schema）先把表/列/索引
// 改成 golib v1.43.5 的两表形态（v45），再被 v46 自动转成 v1.43.7 的三表；旧数据逐行保留。
func TestMigrationV45RenamesFilestoreTables(t *testing.T) {
	ctx := context.Background()
	raw := seedLegacyFilestoreV45(t)

	// 先只跑到 v45：验证本步自己的改名结果（两表形态）。
	migrateUpTo(t, raw, 45)
	if v, _ := raw.SchemaVersion(ctx); v != 45 {
		t.Fatalf("跑到 v45 后版本应 == 45，got %d", v)
	}
	tables := tableNamesV46(t, raw)
	if tables["core_file_upload"] {
		t.Fatal("v45 后旧表 core_file_upload 不应再存在（已改名 core_file）")
	}
	if !tables["core_file"] || !tables["core_file_blob"] {
		t.Fatalf("v45 后应有 core_file 与 core_file_blob：%v", tables)
	}
	if !hasColumn(t, raw, "core_file", "blob_id") || !hasColumn(t, raw, "core_file", "multipart_upload_id") {
		t.Fatal("v45 后 core_file 应有 blob_id / multipart_upload_id 列")
	}
	if hasColumn(t, raw, "core_file", "file_id") || hasColumn(t, raw, "core_file", "upload_id") {
		t.Fatal("v45 后 core_file 不应再有 file_id / upload_id 列")
	}
	wantIdx := []string{
		"uk_app_content_hash", "idx_core_file_deleted_at", "idx_core_file_blob_id",
		"idx_core_file_multipart_upload_id", "idx_core_file_status", "idx_core_file_scene",
	}
	for _, idx := range wantIdx {
		if !indexExistsV46(t, raw, idx) {
			t.Fatalf("v45 后新索引 %s 应存在", idx)
		}
	}
	oldIdx := []string{
		"uk_app_app_hash", "idx_core_file_upload_deleted_at", "idx_core_file_upload_file_id",
		"idx_core_file_upload_upload_id", "idx_core_file_upload_status", "idx_core_file_upload_scene",
	}
	for _, idx := range oldIdx {
		if indexExistsV46(t, raw, idx) {
			t.Fatalf("v45 后旧索引 %s 不应再存在", idx)
		}
	}

	// 再跑到最新（v46）：两表 → 三表；数据由 v46 测试细验，这里验证链路与可被 filestore.Migrate 接受。
	if err := raw.Migrate(ctx); err != nil {
		t.Fatalf("v45 → 最新 Migrate: %v", err)
	}
	if v, _ := raw.SchemaVersion(ctx); v != latestSchemaVersion() {
		t.Fatalf("升级后 schema 版本应 == %d，got %d", latestSchemaVersion(), v)
	}
	tables = tableNamesV46(t, raw)
	for _, tbl := range []string{"core_file", "core_file_blob", "core_file_upload"} {
		if !tables[tbl] {
			t.Fatalf("v46 后 %s 表应存在：%v", tbl, tables)
		}
	}
	if !hasColumn(t, raw, "core_file_upload", "mode") {
		t.Fatal("v46 后 core_file_upload 应是新上传任务表（有 mode 列）")
	}
	if hasColumn(t, raw, "core_file", "status") || hasColumn(t, raw, "core_file", "multipart_upload_id") {
		t.Fatal("v46 后 core_file 不应再有 status / multipart_upload_id 列")
	}

	var blobID, name string
	if err := raw.db.Raw(`SELECT blob_id, name FROM core_file WHERE id='file_1'`).Row().Scan(&blobID, &name); err != nil {
		t.Fatalf("读 v46 后的 core_file 行: %v", err)
	}
	if blobID != "blob_1" || name != "a.png" {
		t.Fatalf("v46 后 core_file 行应保留 blob_id/name，got %q/%q", blobID, name)
	}
	var uri string
	if err := raw.db.Raw(`SELECT storage_uri FROM core_file_blob WHERE id='blob_1'`).Row().Scan(&uri); err != nil || uri == "" {
		t.Fatalf("v46 后 core_file_blob 行应保留 storage_uri，got %q err=%v", uri, err)
	}

	// v46 之后新的 filestore.Migrate 必须放行（旧两表还在时它报 legacy or mixed schema）。
	if err := attachmentstore.Migrate(raw.DB()); err != nil {
		t.Fatalf("v46 之后 filestore.Migrate 应成功: %v", err)
	}

	// 幂等：再跑一次 Migrate 不改任何东西。
	if err := raw.Migrate(ctx); err != nil {
		t.Fatalf("重复 Migrate: %v", err)
	}
}

// TestMigrationV45FreshDBNoop：新库（无 filestore 表）跑完整迁移不应被 v45/v46 的
// ALTER/回填打红；随后 filestore.Migrate 正常建出 v1.43.7 三表。
func TestMigrationV45FreshDBNoop(t *testing.T) {
	ctx := context.Background()
	s := openTestDB(t)
	if v, err := s.SchemaVersion(ctx); err != nil || v != latestSchemaVersion() {
		t.Fatalf("新库应迁到最新 v%d，got %d (err=%v)", latestSchemaVersion(), v, err)
	}
	if tables := tableNamesV46(t, s); tables["core_file"] || tables["core_file_blob"] || tables["core_file_upload"] {
		t.Fatalf("新库在 filestore.Migrate 之前不应有 core_file* 表：%v", tables)
	}
	if err := attachmentstore.Migrate(s.DB()); err != nil {
		t.Fatalf("新库 filestore.Migrate: %v", err)
	}
	if tables := tableNamesV46(t, s); !tables["core_file"] || !tables["core_file_blob"] || !tables["core_file_upload"] {
		t.Fatalf("filestore.Migrate 后应有三表：%v", tables)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("建完三表后重复 Migrate（v46 应识别目标三表并跳过）: %v", err)
	}
}

// TestMigrationV45DoesNotMisdetectNewUploadTaskTable：v45 的旧 schema 判定必须按列——
// v1.43.7 的 `core_file_upload` 是上传任务表（有 mode、无 upload_id），不能因同名就触发
// 旧表改名；v46 也应识别出已是目标三表并跳过。
func TestMigrationV45DoesNotMisdetectNewUploadTaskTable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "v44-with-new-schema.db")
	db, err := dbclient.Open(path)
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	raw := New(db)
	raw.path = path
	t.Cleanup(func() { _ = raw.Close() })
	migrateUpTo(t, raw, 44)

	// 模拟库在 v44 上已经建出 v1.43.7 目标三表（例如工具/旧进程先跑过 filestore.Migrate）。
	if err := attachmentstore.Migrate(raw.DB()); err != nil {
		t.Fatalf("先建目标三表: %v", err)
	}
	if err := raw.db.Exec(`INSERT INTO core_file_upload (id, created_at, updated_at, mode, status, name, scene, storage_uri, multipart_upload_id, expires_at)
		VALUES ('up_1', ?, ?, 'presigned', 'uploading', 'x', '', '', '', ?)`,
		time.Now().UTC(), time.Now().UTC(), time.Now().UTC().Add(time.Hour)).Error; err != nil {
		t.Fatalf("插目标上传任务行: %v", err)
	}

	if err := raw.Migrate(ctx); err != nil {
		t.Fatalf("v44 + 目标三表 跑 v45/v46 应成功（按列判定、不误改名）: %v", err)
	}
	if v, _ := raw.SchemaVersion(ctx); v != latestSchemaVersion() {
		t.Fatalf("迁移后版本应 == %d，got %d", latestSchemaVersion(), v)
	}
	// 新上传任务表没被改名/破坏：原表仍在、行还在、mode 列在。
	var mode string
	if err := raw.db.Raw(`SELECT mode FROM core_file_upload WHERE id='up_1'`).Row().Scan(&mode); err != nil || mode != "presigned" {
		t.Fatalf("目标上传任务行应原样保留，got mode=%q err=%v", mode, err)
	}
	if !hasColumn(t, raw, "core_file_upload", "mode") || !hasColumn(t, raw, "core_file_blob", "content_hash") {
		t.Fatal("目标三表结构应保持不变")
	}
	if err := attachmentstore.Migrate(raw.DB()); err != nil {
		t.Fatalf("迁移后 filestore.Migrate 应成功: %v", err)
	}
}
