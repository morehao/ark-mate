package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/morehao/ark-mate/internal/infra/attachmentstore"
	"github.com/morehao/ark-mate/internal/infra/dbclient"
)

// v1435FilestoreDDL 是 golib v1.43.5 / v1.43.6 的两表 filestore schema（v45 之后的形态，
// v46 的输入）。手写**历史字面量**：表/列/索引名都是当时那一版。
var v1435FilestoreDDL = []string{
	"CREATE TABLE `core_file_blob` (`id` varchar(36),`created_at` datetime NOT NULL,`updated_at` datetime NOT NULL,`app_id` varchar(64) NOT NULL DEFAULT \"\",`content_hash` varchar(64) NOT NULL DEFAULT \"\",`size` integer NOT NULL DEFAULT 0,`storage_uri` varchar(512) NOT NULL DEFAULT \"\",PRIMARY KEY (`id`))",
	"CREATE UNIQUE INDEX `uk_app_content_hash` ON `core_file_blob`(`app_id`,`content_hash`)",
	"CREATE TABLE `core_file` (`id` varchar(36),`created_at` datetime,`updated_at` datetime,`deleted_at` datetime,`app_id` varchar(64) NOT NULL DEFAULT \"\",`blob_id` varchar(36) NOT NULL DEFAULT \"\",`multipart_upload_id` varchar(128) NOT NULL DEFAULT \"\",`name` varchar(256) NOT NULL DEFAULT \"\",`mime_type` varchar(128) NOT NULL DEFAULT \"\",`status` varchar(32) NOT NULL DEFAULT \"uploading\",`scene` varchar(64) NOT NULL DEFAULT \"\",PRIMARY KEY (`id`))",
	"CREATE INDEX `idx_core_file_deleted_at` ON `core_file`(`deleted_at`)",
	"CREATE INDEX `idx_core_file_blob_id` ON `core_file`(`blob_id`)",
	"CREATE INDEX `idx_core_file_multipart_upload_id` ON `core_file`(`multipart_upload_id`)",
	"CREATE INDEX `idx_core_file_status` ON `core_file`(`status`)",
	"CREATE INDEX `idx_core_file_scene` ON `core_file`(`scene`)",
}

// writeLocalBlobForStoreTest 把对象字节按本地驱动布局写到 `<baseDir>/data/ark-mate/<key>`，
// 返回 storage_uri（`file:///ark-mate/<key>`）、实际 SHA-256 与大小。
func writeLocalBlobForStoreTest(t *testing.T, baseDir, key string, data []byte) (uri, hash string, size int64) {
	t.Helper()
	p := filepath.Join(baseDir, "data", "ark-mate", filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("建对象目录: %v", err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("写对象字节: %v", err)
	}
	sum := sha256.Sum256(data)
	return "file:///ark-mate/" + key, hex.EncodeToString(sum[:]), int64(len(data))
}

func tableNamesV46(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	rows, err := s.db.Raw(`SELECT name FROM sqlite_master WHERE type='table'`).Rows()
	if err != nil {
		t.Fatalf("查 sqlite_master 表: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		out[name] = true
	}
	return out
}

func indexExistsV46(t *testing.T, s *Store, name string) bool {
	t.Helper()
	var n int
	if err := s.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Row().Scan(&n); err != nil {
		t.Fatalf("查索引 %s: %v", name, err)
	}
	return n == 1
}

// seedV45TwoTableDB 造一个停在 v45 且带 golib v1.43.5 两表 filestore schema 的库（v46 的真实输入）。
// 返回库路径与默认附件根目录（`<库所在目录>/attachments`）。
func seedV45TwoTableDB(t *testing.T) (path, baseDir string, raw *Store) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "mate.db")
	baseDir = filepath.Join(dir, "attachments")
	db, err := dbclient.Open(path)
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	raw = New(db)
	raw.path = path
	migrateUpTo(t, raw, 45)
	for _, stmt := range v1435FilestoreDDL {
		if err := raw.db.Exec(stmt).Error; err != nil {
			t.Fatalf("建 v1.43.5 两表 schema: %v (%s)", err, stmt)
		}
	}
	return path, baseDir, raw
}

// TestMigrationV46ConvertsTwoTablesToThree：v1.43.5 两表 → v1.43.7 三表的完整回填口径：
//   - 同实际内容（即使旧 content_hash 是伪造/非标准指纹、旧 size 不符）合并成一条全局 Blob；
//   - 主记录 = 最早创建、同时间按 ID 排序；storage_uri / created_at 取主记录，MIME 用实际内容识别；
//   - File 保留原 id/app_id/name/scene/时间戳/软删除状态并改指主记录；在途 File 与未引用 Blob 不迁移；
//   - 新 core_file_upload 为空表；索引换成目标三表那一套；
//   - 迁移后 filestore.Migrate 放行、真实 filestore 读得到旧 File（已软删的那条仍不可见）。
func TestMigrationV46ConvertsTwoTablesToThree(t *testing.T) {
	ctx := context.Background()
	path, baseDir, raw := seedV45TwoTableDB(t)

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hello := []byte("hello")
	uri1, hashHello, sizeHello := writeLocalBlobForStoreTest(t, baseDir, "files/aa/b1", hello)
	uri2, _, _ := writeLocalBlobForStoreTest(t, baseDir, "files/bb/b2", hello)
	world := []byte("world")
	uri3, hashWorld, sizeWorld := writeLocalBlobForStoreTest(t, baseDir, "files/cc/b3", world)
	// 未被引用的旧 Blob（对象文件故意不写：回填只回读被已完成 File 引用的对象）。
	uri4 := "file:///ark-mate/files/dd/b4"
	ghostHash := sha256.Sum256([]byte("ghost"))

	exec := func(q string, args ...any) {
		t.Helper()
		if err := raw.db.Exec(q, args...).Error; err != nil {
			t.Fatalf("seed: %v (%s)", err, q)
		}
	}
	// 旧 Blob：b1 是标准 SHA-256；b2 内容是 "hello" 但旧哈希是非标准指纹、旧 size 故意写错，
	// 用于证明「按实际内容回读分组」而不是按旧哈希/旧 size 合并；b3 是另一份内容；b4 未引用。
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b1", t0, t0, "", hashHello, sizeHello, uri1)
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b2", t0.Add(time.Hour), t0.Add(time.Hour), "app-b", "legacy-fp-b", int64(999), uri2)
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b3", t0, t0, "app-a", hashWorld, sizeWorld, uri3)
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b4", t0, t0, "", hex.EncodeToString(ghostHash[:]), int64(5), uri4)

	// 旧 File：f1/f3 正常完成，f2 完成但已软删，f4 在途（status != completed，不迁移）。
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f1", t0, t0.Add(10*time.Second), nil, "", "b1", "", "a.txt", "text/plain", "completed", "s1")
	f2Deleted := t0.Add(3 * time.Hour)
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f2", t0.Add(time.Minute), t0.Add(2*time.Minute), f2Deleted, "app-b", "b2", "", "b.txt", "image/png", "completed", "s2")
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f3", t0.Add(time.Hour), t0.Add(time.Hour), nil, "app-a", "b3", "", "c.bin", "", "completed", "")
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f4", t0.Add(4*time.Hour), t0.Add(4*time.Hour), nil, "", "b1", "mp-1", "inflight.txt", "text/plain", "uploading", "")

	if err := raw.Close(); err != nil {
		t.Fatalf("关旧库: %v", err)
	}

	st, err := Open(path, WithAttachmentBaseDir(baseDir))
	if err != nil {
		t.Fatalf("v45 两表 → v46 三表 Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if v, _ := st.SchemaVersion(ctx); v != latestSchemaVersion() {
		t.Fatalf("升级后版本应 == %d，got %d", latestSchemaVersion(), v)
	}

	// 表与列形态：三表在；旧列消失、新列在。
	tables := tableNamesV46(t, st)
	for _, tbl := range []string{"core_file", "core_file_blob", "core_file_upload"} {
		if !tables[tbl] {
			t.Fatalf("v46 后 %s 表应存在：%v", tbl, tables)
		}
	}
	for _, bad := range []struct{ table, col string }{
		{"core_file_blob", "app_id"}, {"core_file_blob", "updated_at"},
		{"core_file", "status"}, {"core_file", "multipart_upload_id"},
		{"core_file", "mime_type"}, {"core_file", "content_hash"},
	} {
		if hasColumn(t, st, bad.table, bad.col) {
			t.Fatalf("v46 后 %s 不应再有旧列 %s", bad.table, bad.col)
		}
	}
	for _, good := range []struct{ table, col string }{
		{"core_file_blob", "mime_type"}, {"core_file_blob", "content_hash"}, {"core_file_blob", "storage_uri"},
		{"core_file", "blob_id"}, {"core_file", "deleted_at"},
		{"core_file_upload", "mode"}, {"core_file_upload", "status"}, {"core_file_upload", "file_id"},
		{"core_file_upload", "expected_hash"}, {"core_file_upload", "expected_size"},
		{"core_file_upload", "storage_uri"}, {"core_file_upload", "multipart_upload_id"},
		{"core_file_upload", "expires_at"}, {"core_file_upload", "completed_at"},
	} {
		if !hasColumn(t, st, good.table, good.col) {
			t.Fatalf("v46 后 %s 应有列 %s", good.table, good.col)
		}
	}

	// 索引：目标三表全套在、旧两表索引名消失。
	for _, idx := range []string{
		"uk_core_file_blob_content_hash", "uk_core_file_blob_storage_uri",
		"idx_core_file_deleted_at", "idx_core_file_blob_id",
		"uk_core_file_upload_file_id", "idx_core_file_upload_status_expires_at", "idx_core_file_upload_deleted_at",
	} {
		if !indexExistsV46(t, st, idx) {
			t.Fatalf("v46 后目标索引 %s 应存在", idx)
		}
	}
	for _, idx := range []string{
		"uk_app_content_hash", "idx_core_file_multipart_upload_id", "idx_core_file_status", "idx_core_file_scene",
	} {
		if indexExistsV46(t, st, idx) {
			t.Fatalf("v46 后旧索引 %s 不应再存在", idx)
		}
	}

	// Blob：只有 hello / world 两条全局 Blob；主记录取最早创建的 b1（不是 b2）。
	if n := countRows(t, st, "core_file_blob"); n != 2 {
		t.Fatalf("v46 后 core_file_blob 应 2 行（hello 合并 + world），got %d", n)
	}
	if n := countRows(t, st, "core_file"); n != 3 {
		t.Fatalf("v46 后 core_file 应 3 行（f1/f2/f3，f4 在途不迁移），got %d", n)
	}
	if n := countRows(t, st, "core_file_upload"); n != 0 {
		t.Fatalf("v46 后 core_file_upload 应为空表，got %d 行", n)
	}
	var blobIDStolen string
	if err := st.db.Raw(`SELECT id FROM core_file_blob WHERE id IN ('b2','b4') LIMIT 1`).Row().Scan(&blobIDStolen); err == nil {
		t.Fatalf("b2（同内容非主记录）/ b4（未引用）不应出现在新 core_file_blob，got %q", blobIDStolen)
	}

	var (
		createdAt                         time.Time
		contentHash, mimeType, storageURI string
		size                              int64
	)
	if err := st.db.Raw(`SELECT created_at, content_hash, size, mime_type, storage_uri FROM core_file_blob WHERE id='b1'`).
		Row().Scan(&createdAt, &contentHash, &size, &mimeType, &storageURI); err != nil {
		t.Fatalf("读 b1 Blob: %v", err)
	}
	if !createdAt.Equal(t0) || contentHash != hashHello || size != sizeHello {
		t.Fatalf("b1 Blob 元数据不符: created=%v hash=%q size=%d", createdAt, contentHash, size)
	}
	if mimeType != "text/plain; charset=utf-8" {
		t.Fatalf("b1 Blob MIME 应为实际内容识别结果 text/plain; charset=utf-8，got %q", mimeType)
	}
	if storageURI != uri1 {
		t.Fatalf("b1 Blob 应保留主记录 storage_uri %q，got %q", uri1, storageURI)
	}
	if err := st.db.Raw(`SELECT created_at, content_hash, size, mime_type, storage_uri FROM core_file_blob WHERE id='b3'`).
		Row().Scan(&createdAt, &contentHash, &size, &mimeType, &storageURI); err != nil {
		t.Fatalf("读 b3 Blob: %v", err)
	}
	if contentHash != hashWorld || size != sizeWorld || mimeType != "text/plain; charset=utf-8" || storageURI != uri3 {
		t.Fatalf("b3 Blob 元数据不符: hash=%q size=%d mime=%q uri=%q", contentHash, size, mimeType, storageURI)
	}

	// File：f1/f2/f3 保留原 id 与字段；f2.b2 → b1、f3.b3 → b3；f2 软删除时间保留；f4 不在。
	readFile := func(id string) (created, updated time.Time, deleted sql.NullTime, appID, blobID, name, scene string) {
		t.Helper()
		err := st.db.Raw(`SELECT created_at, updated_at, deleted_at, app_id, blob_id, name, scene FROM core_file WHERE id = ?`, id).
			Row().Scan(&created, &updated, &deleted, &appID, &blobID, &name, &scene)
		if err != nil {
			t.Fatalf("读 core_file %s: %v", id, err)
		}
		return
	}
	c1, u1, d1, a1, b1, n1, s1 := readFile("f1")
	if !c1.Equal(t0) || !u1.Equal(t0.Add(10*time.Second)) || d1.Valid || a1 != "" || b1 != "b1" || n1 != "a.txt" || s1 != "s1" {
		t.Fatalf("f1 保留字段不符: created=%v updated=%v deleted=%+v app=%q blob=%q name=%q scene=%q", c1, u1, d1, a1, b1, n1, s1)
	}
	c2, _, d2, a2, b2, n2, s2 := readFile("f2")
	if !c2.Equal(t0.Add(time.Minute)) || !d2.Valid || !d2.Time.Equal(f2Deleted) || a2 != "app-b" || b2 != "b1" || n2 != "b.txt" || s2 != "s2" {
		t.Fatalf("f2 保留字段/去重映射不符: created=%v deleted=%+v app=%q blob=%q name=%q scene=%q", c2, d2, a2, b2, n2, s2)
	}
	_, _, d3, a3, b3, n3, _ := readFile("f3")
	if d3.Valid || a3 != "app-a" || b3 != "b3" || n3 != "c.bin" {
		t.Fatalf("f3 保留字段不符: deleted=%+v app=%q blob=%q name=%q", d3, a3, b3, n3)
	}
	var f4Rows int
	if err := st.db.Raw(`SELECT COUNT(*) FROM core_file WHERE id='f4'`).Row().Scan(&f4Rows); err != nil || f4Rows != 0 {
		t.Fatalf("在途 File f4 不应迁移进 core_file：n=%d err=%v", f4Rows, err)
	}

	// 迁移后 filestore.Migrate 必须放行（目标三表签名），且幂等。
	if err := attachmentstore.Migrate(st.DB()); err != nil {
		t.Fatalf("v46 之后 filestore.Migrate 应成功: %v", err)
	}
	if err := attachmentstore.Migrate(st.DB()); err != nil {
		t.Fatalf("filestore.Migrate 应幂等: %v", err)
	}

	// 真实 filestore 读：f1 可读回字节与内容元数据；已软删的 f2 不可见（软删状态真被保留）。
	blobs, err := attachmentstore.New(st.DB(), attachmentstore.Options{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("attachmentstore.New: %v", err)
	}
	detail, err := blobs.Get(ctx, "f1")
	if err != nil {
		t.Fatalf("filestore.Get(f1): %v", err)
	}
	if detail.ID != "f1" || detail.BlobID != "b1" || detail.Name != "a.txt" || detail.Scene != "s1" ||
		detail.ContentHash != hashHello || detail.Size != sizeHello || detail.MimeType != "text/plain; charset=utf-8" {
		t.Fatalf("filestore.Get(f1) 结果不符: %+v", detail)
	}
	rc, _, err := blobs.Open(ctx, "f1")
	if err != nil {
		t.Fatalf("filestore.Open(f1): %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotBytes) != string(hello) {
		t.Fatalf("filestore.Open(f1) 字节不符: %q err=%v", string(gotBytes), err)
	}
	if _, err := blobs.Get(ctx, "f2"); err == nil {
		t.Fatal("已软删的 f2 迁移后应仍不可见（filestore.Get 应报错）")
	}
	if _, err := blobs.Get(ctx, "f3"); err != nil {
		t.Fatalf("filestore.Get(f3): %v", err)
	}

	// 幂等：再跑一次自管 Migrate / 重新打开库都不改数据。
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("重复 Migrate: %v", err)
	}
	reopened, err := Open(path, WithAttachmentBaseDir(baseDir))
	if err != nil {
		t.Fatalf("重新 Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if n := countRows(t, reopened, "core_file"); n != 3 {
		t.Fatalf("重新打开后 core_file 应仍 3 行，got %d", n)
	}
}

// TestMigrationV46FallsBackToStoredSHA256WhenObjectUnreadable：旧对象不可读时，若旧
// content_hash 是 64 位十六进制 SHA-256（v1.43.5 对这类声明已做过实测校验），按旧哈希/大小
// 与最早 File 的 mime_type 兜底回填（不让一个坏附件阻断整库启动），File 原样保留。
func TestMigrationV46FallsBackToStoredSHA256WhenObjectUnreadable(t *testing.T) {
	path, baseDir, raw := seedV45TwoTableDB(t)
	t0 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	sum := sha256.Sum256([]byte("missing-bytes"))
	storedHash := hex.EncodeToString(sum[:])
	missingURI := "file:///ark-mate/files/ee/missing"
	exec := func(q string, args ...any) {
		t.Helper()
		if err := raw.db.Exec(q, args...).Error; err != nil {
			t.Fatalf("seed: %v (%s)", err, q)
		}
	}
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b1", t0, t0, "", storedHash, int64(14), missingURI)
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f1", t0, t0, nil, "", "b1", "", "a.png", "image/png", "completed", "")
	if err := raw.Close(); err != nil {
		t.Fatalf("关旧库: %v", err)
	}

	st, err := Open(path, WithAttachmentBaseDir(baseDir))
	if err != nil {
		t.Fatalf("对象不可读但旧哈希是 SHA-256 时应兜底成功: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var hash, mime, uri string
	var size int64
	if err := st.db.Raw(`SELECT content_hash, size, mime_type, storage_uri FROM core_file_blob WHERE id='b1'`).
		Row().Scan(&hash, &size, &mime, &uri); err != nil {
		t.Fatalf("读兜底 Blob: %v", err)
	}
	if hash != storedHash || size != 14 || mime != "image/png" || uri != missingURI {
		t.Fatalf("兜底 Blob 不符: hash=%q size=%d mime=%q uri=%q", hash, size, mime, uri)
	}
	if n := countRows(t, st, "core_file"); n != 1 {
		t.Fatalf("File 行应保留，got %d", n)
	}
	if err := attachmentstore.Migrate(st.DB()); err != nil {
		t.Fatalf("兜底迁移后 filestore.Migrate 应成功: %v", err)
	}
}

// TestMigrationV46RejectsUnreadableObjectWithoutSHA256：对象不可读且旧哈希不是 SHA-256 时
// 无法确定真实内容摘要 → 报错拒绝迁移并整体回滚（库仍是 v45 两表，旧数据原样）。
func TestMigrationV46RejectsUnreadableObjectWithoutSHA256(t *testing.T) {
	path, baseDir, raw := seedV45TwoTableDB(t)
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	exec := func(q string, args ...any) {
		t.Helper()
		if err := raw.db.Exec(q, args...).Error; err != nil {
			t.Fatalf("seed: %v (%s)", err, q)
		}
	}
	exec(`INSERT INTO core_file_blob (id, created_at, updated_at, app_id, content_hash, size, storage_uri) VALUES (?,?,?,?,?,?,?)`,
		"b1", t0, t0, "", "legacy-fp", int64(3), "file:///ark-mate/files/ff/missing")
	exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f1", t0, t0, nil, "", "b1", "", "a.txt", "text/plain", "completed", "")
	if err := raw.Close(); err != nil {
		t.Fatalf("关旧库: %v", err)
	}

	_, err := Open(path, WithAttachmentBaseDir(baseDir))
	if err == nil {
		t.Fatal("对象不可读且旧哈希非 SHA-256 时应拒绝迁移")
	}
	if !strings.Contains(err.Error(), "旧 content_hash 不是 SHA-256") {
		t.Fatalf("错误应说明旧哈希不是 SHA-256，got: %v", err)
	}

	// 回滚核验：用裸句柄（不跑 Migrate）读旧库，仍是 v45 两表、数据原样。
	db, oerr := dbclient.Open(path)
	if oerr != nil {
		t.Fatalf("重开库: %v", oerr)
	}
	check := New(db)
	check.path = path
	defer func() { _ = check.Close() }()
	if v, _ := check.SchemaVersion(context.Background()); v != 45 {
		t.Fatalf("失败的 v46 应整体回滚，schema 版本仍 45，got %d", v)
	}
	tables := tableNamesV46(t, check)
	if tables["core_file_upload"] {
		t.Fatalf("回滚后不应留下 core_file_upload：%v", tables)
	}
	var name string
	if err := check.db.Raw(`SELECT name FROM core_file WHERE id='f1'`).Row().Scan(&name); err != nil || name != "a.txt" {
		t.Fatalf("回滚后旧 core_file 行应原样：name=%q err=%v", name, err)
	}
	var oldHash string
	if err := check.db.Raw(`SELECT content_hash FROM core_file_blob WHERE id='b1'`).Row().Scan(&oldHash); err != nil || oldHash != "legacy-fp" {
		t.Fatalf("回滚后旧 core_file_blob 行应原样：hash=%q err=%v", oldHash, err)
	}
}

// TestMigrationV46RejectsDanglingFileBlobReference：File 引用的旧 Blob 行不存在（悬挂引用）
// 必须报错并回滚，不能悄悄丢掉 File。
func TestMigrationV46RejectsDanglingFileBlobReference(t *testing.T) {
	path, baseDir, raw := seedV45TwoTableDB(t)
	t0 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if err := raw.db.Exec(`INSERT INTO core_file (id, created_at, updated_at, deleted_at, app_id, blob_id, multipart_upload_id, name, mime_type, status, scene) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"f1", t0, t0, nil, "", "no-such-blob", "", "a.txt", "text/plain", "completed", "").Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关旧库: %v", err)
	}
	_, err := Open(path, WithAttachmentBaseDir(baseDir))
	if err == nil {
		t.Fatal("File 引用不存在的旧 Blob 应拒绝迁移")
	}
	if !strings.Contains(err.Error(), "悬挂引用") {
		t.Fatalf("错误应说明悬挂引用，got: %v", err)
	}
	db, oerr := dbclient.Open(path)
	if oerr != nil {
		t.Fatalf("重开库: %v", oerr)
	}
	check := New(db)
	check.path = path
	defer func() { _ = check.Close() }()
	if v, _ := check.SchemaVersion(context.Background()); v != 45 {
		t.Fatalf("失败的 v46 应整体回滚，schema 版本仍 45，got %d", v)
	}
	if n := countRows(t, check, "core_file"); n != 1 {
		t.Fatalf("回滚后旧 File 行应原样，got %d", n)
	}
}
