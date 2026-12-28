package store

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// 本文件是 **v45**（golib filestore v1.43.5 的表改名迁移）的版本步本体。
//
// 为什么需要它：golib v1.43.5 把 filestore 拆成「逻辑文件（core_file）＋物理内容
// （core_file_blob）」两张表，**旧的 `core_file` 改名 `core_file_blob`、旧的
// `core_file_upload` 改名 `core_file`**，新 `core_file` 的 `file_id` → `blob_id`、
// `upload_id` → `multipart_upload_id`，索引也整体改名（见 golib
// `filestore/migrations/postgres.sql`）。golib 的 `filestore.Migrate`（= AutoMigrate）
// **只建新表，不转换旧表**：旧表还在时它会直接报 "legacy or mixed schema" 拒绝启动。
//
// 所以这一版是**一次性表改名**（纯改名，行数/值逐行不动、无数据丢失）：
//
//	core_file        → core_file_blob
//	core_file_upload → core_file
//	core_file.file_id   → blob_id
//	core_file.upload_id → multipart_upload_id
//	uk_app_app_hash → uk_app_content_hash（建在 core_file_blob 上）
//	idx_core_file_upload_* → idx_core_file_*
//
// SQLite 的 `ALTER TABLE … RENAME TO` **不会顺手改索引名**，`ALTER INDEX … RENAME`
// 在 SQLite 里也不存在——所以索引一律 `DROP INDEX` 旧名 + `CREATE INDEX` 新名（列定义
// 参照 golib v1.43.5 的 fresh schema，用字面量）。`RENAME COLUMN` 会改写引用该列的
// 索引定义，故先改列名再重建索引。
//
// **条件执行（`apply`）**：迁移内核按版本号无条件重放 v1..v46，新库（还没有任何
// filestore 表）上这几条 `ALTER TABLE` 会因表不存在而整步失败。所以本步放在 `apply`
// 里先探测，且**必须按列判旧 schema，不能按表名判**：golib v1.43.7 又启用了
// `core_file_upload` 这个表名，但它现在是**上传任务表**（有 `mode` 列、没有旧列
// `upload_id`）。只按 `HasTable("core_file_upload")` 判会把 v1.43.7 新库误认成旧库，
// 进而对 `core_file` / `core_file_upload` 做旧改名。
//
// 判定口径：
//   - 没有 `core_file_upload` 表 → 新库 / v1.43.5 两表 / v1.43.7 三表，本步不动；
//   - 有 `core_file_upload` 且有 `mode` 列（且无旧 `upload_id`）→ v1.43.7 上传任务表，本步不动；
//   - 有 `core_file_upload` 且有旧 `file_id` / `upload_id` 列（无 `mode`）→ 旧 v1.41.2 schema，执行改名。
//
// 语句里的表名/列名/索引名都是**字面量**（与 v15–v44 同一纪律：版本步只许写当时那一版
// 的名字，绝不引用 `model.TableName*` 或 Go 字段名）。
var migrationV45 = migration{
	version: 45,
	name:    "golib filestore v1.43.5 表改名：core_file→core_file_blob，core_file_upload→core_file，file_id→blob_id，upload_id→multipart_upload_id，索引改名",
	// 备份：本步改了既有表的表名/列名（纯改名，无数据丢失）。旧二进制对 v45 库**拒绝
	// 启动**（`latestSchemaVersion` 前进），备份是唯一的回退窗口（与 v12/v13/v15–v25 同档）。
	backup: "v45",
	apply:  migrateV45,
}

// migrateV45 执行 v45 的表改名。**只在旧 filestore schema 存在时**才动（新库/已迁移的库
// 直接返回）。
func migrateV45(ctx context.Context, tx *gorm.DB, _ *Store) error {
	db := tx.WithContext(ctx)
	m := db.Migrator()

	if !m.HasTable("core_file_upload") {
		// 新库（golib filestore 表尚未建）或 v1.43.5 两表 / v1.43.7 三表（无旧上传表）
		// —— 都不需要改名。两表→三表由 v46 做；空库由随后 `attachmentstore.Migrate` 建表。
		return nil
	}
	if m.HasColumn("core_file_upload", "mode") && !m.HasColumn("core_file_upload", "upload_id") {
		// golib v1.43.7 的新 `core_file_upload`（上传任务表）：同名不同物，绝不能当旧表改名。
		return nil
	}
	if m.HasColumn("core_file_upload", "mode") {
		return fmt.Errorf("v45: core_file_upload 同时含新列 mode 与旧列 upload_id（混合 schema，拒绝改名）")
	}
	if !m.HasTable("core_file") {
		return fmt.Errorf("v45: 旧 filestore schema 不完整：有 core_file_upload 但没有 core_file")
	}
	if !m.HasColumn("core_file_upload", "file_id") || !m.HasColumn("core_file_upload", "upload_id") {
		return fmt.Errorf("v45: core_file_upload 既无新列 mode，也缺少旧列 file_id/upload_id（schema 形态与预期不符）")
	}

	stmts := []string{
		// 1) 表改名（顺序敏感：先把 core_file 让出来，再把 core_file_upload 顶上去）。
		`ALTER TABLE core_file RENAME TO core_file_blob`,
		`ALTER TABLE core_file_upload RENAME TO core_file`,

		// 2) 新 core_file 的两列改名（先改名：RENAME COLUMN 会改写引用该列的索引定义）。
		`ALTER TABLE core_file RENAME COLUMN file_id TO blob_id`,
		`ALTER TABLE core_file RENAME COLUMN upload_id TO multipart_upload_id`,

		// 3) 索引改名：SQLite 没有 ALTER INDEX RENAME → DROP 旧名 + 用新名重建。
		//    uk_app_app_hash 建在（改名后的）core_file_blob 上。
		`DROP INDEX uk_app_app_hash`,
		`CREATE UNIQUE INDEX uk_app_content_hash ON core_file_blob(app_id, content_hash)`,
		`DROP INDEX idx_core_file_upload_deleted_at`,
		`CREATE INDEX idx_core_file_deleted_at ON core_file(deleted_at)`,
		`DROP INDEX idx_core_file_upload_file_id`,
		`CREATE INDEX idx_core_file_blob_id ON core_file(blob_id)`,
		`DROP INDEX idx_core_file_upload_upload_id`,
		`CREATE INDEX idx_core_file_multipart_upload_id ON core_file(multipart_upload_id)`,
		`DROP INDEX idx_core_file_upload_status`,
		`CREATE INDEX idx_core_file_status ON core_file(status)`,
		`DROP INDEX idx_core_file_upload_scene`,
		`CREATE INDEX idx_core_file_scene ON core_file(scene)`,
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("v45: %w（%s）", err, stmt)
		}
	}
	return nil
}
