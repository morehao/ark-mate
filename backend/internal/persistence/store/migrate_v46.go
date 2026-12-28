package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/morehao/golib/glog"
	"github.com/morehao/golib/storage"
	"gorm.io/gorm"
)

// 本文件是 **v46**（golib filestore v1.43.7 全局去重三表）的版本步本体。
//
// 为什么需要它：golib v1.43.7（#196）把 filestore 从「逻辑文件（core_file）+ 物理内容
// （core_file_blob）」两表改成**三表**：
//   - `core_file_blob` 变成**全局内容登记**（去掉 app_id / updated_at，content_hash 与
//     storage_uri 各自全局唯一）；
//   - `core_file` 只保留业务引用（app_id / blob_id / name / scene，去掉 status /
//     multipart_upload_id / mime_type / content_hash）；
//   - **新增同名表 `core_file_upload`** 承载上传任务（mode / status / expected_* /
//     storage_uri / multipart_upload_id / expires_at / completed_at），**不是** v1.43.5
//     之前那张上传记录表。
//
// v1.43.7 的 `filestore.Migrate` 只认「空库」或「目标三表且无旧列」，旧两表（v1.43.5 /
// v1.43.6）会直接报 `legacy or mixed schema detected` 拒绝启动。所以这里在自管迁移链
// 末尾（v45 之后、`attachmentstore.Migrate` 之前）把两表转成三表，口径对齐 golib 的
// `filestore/migrations/global_dedup/*.sql` + `filestore/migrations/backfill`：
//
//  1. **按实际内容回读**每个被「已完成」File 引用的旧对象（本地驱动布局
//     `<baseDir>/data/<bucket>/<key>`），计算实际 SHA-256 / 大小 / MIME（与 golib
//     backfill 同源：「不能按旧哈希合并」——旧实现接受非标准指纹，必须按回读结果分组）；
//  2. 同实际内容（同 SHA-256）的多个旧 Blob 合并成一条全局 Blob：主记录 = 最早创建、
//     同时间按 ID 排序（与 golib backfill 一致），旧 BlobID → 主记录 ID 建立映射；
//  3. File 保留原 `id` / `app_id` / `name` / `scene` / 时间戳 / 软删除状态，只把
//     `blob_id` 改指主记录；**在途**（旧 status != completed）任务不迁移（与 golib
//     backfill 一致：停写前完成或终止，切换后重新发起）；未被完成 File 引用的旧 Blob 丢弃；
//     旧物理对象**不在迁移里删除**（与 golib 迁移手册同口径：非主记录的重复对象留在磁盘上，
//     只是不再被任何 Blob 行引用）；
//  4. 新 `core_file_upload` 建空表（旧两表模型里没有任务表，存量在途记录已按 3 丢弃）；
//  5. 整个「建 staging 表 → 灌数据 → 删旧表 → 改名 → 建索引」与迁移版本记账在同一事务里，
//     失败整体回滚（旧表原样保留），迁移前另有 v46 库文件快照备份（`backups/`）。
//
// 异常与保底（不静默）：
//   - File 引用的旧 Blob 行不存在 → 直接报错（悬挂引用无法安全映射），拒绝迁移；
//   - 对象不可读 / URI 非本地 / 附件目录未知 → 若旧 `content_hash` 是 64 位十六进制
//     SHA-256（v1.43.5 起服务端对这种形态做过实测校验），按旧哈希/大小/旧 File.mime_type
//     兜底回填并打 WARN；若旧哈希也不是 SHA-256，则无法确定真实内容摘要 → 报错拒绝迁移
//     （不伪造哈希）。
//   - 在途 File、未被引用的旧 Blob 均打 WARN 说明数量（不静默丢弃）。
//
// 语句里的表名/列名/索引名都是**字面量**（与 v15–v45 同一纪律：版本步只写当时那一版的
// 名字，不引用 golib 实体或 model 常量）。
var migrationV46 = migration{
	version: 46,
	name:    "golib filestore v1.43.7 三表：两表→三表（按实际 SHA-256 全局去重回填 Blob/File，新建空上传任务表）",
	// 备份：本步重写 filestore 三表并删除旧表（数据迁移），旧二进制对 v46 库会拒绝启动
	// （`latestSchemaVersion` 前进），备份是唯一的回退窗口（与 v12/v13/v15–v25 同档）。
	backup: "v46",
	apply:  migrateV46,
}

// v46 旧两表的一行（历史形状，只取迁移需要的列）。
type oldBlobV46 struct {
	ID          string
	CreatedAt   *time.Time
	ContentHash string
	Size        int64
	StorageURI  string
}

type oldFileV46 struct {
	ID        string
	CreatedAt *time.Time
	UpdatedAt *time.Time
	DeletedAt *time.Time
	AppID     string
	BlobID    string
	Name      string
	MimeType  string
	Status    string
	Scene     string
}

// newBlobV46 目标 core_file_blob 的一行。
type newBlobV46 struct {
	ID          string
	CreatedAt   time.Time
	ContentHash string
	Size        int64
	MimeType    string
	StorageURI  string
}

// objectDigestV46 回读对象得到的实际内容摘要。
type objectDigestV46 struct {
	Hash   string
	Size   int64
	Mime   string
	Actual bool // 是否真的回读到字节（false = 旧哈希兜底）
}

// filestoreTargetSchemaV46 判定三表是否已经是 v1.43.7 目标结构。
//
// 与 golib `filestore.Migrate` 的 `isTargetSchema` 同口径：三表都在的前提下，
// 目标签名是 `core_file_upload` 有 `mode` 且旧结构标记列全部消失。
func filestoreTargetSchemaV46(m gorm.Migrator) bool {
	if !m.HasColumn("core_file_upload", "mode") {
		return false
	}
	legacy := []struct{ table, col string }{
		{"core_file_blob", "app_id"},
		{"core_file_blob", "updated_at"},
		{"core_file", "status"},
		{"core_file", "multipart_upload_id"},
		{"core_file", "mime_type"},
		{"core_file", "content_hash"},
	}
	for _, x := range legacy {
		if m.HasColumn(x.table, x.col) {
			return false
		}
	}
	return true
}

// isLegacyTwoTableV46 判定是否 golib v1.43.5 / v1.43.6 的两表形态（v45 之后的库）。
func isLegacyTwoTableV46(m gorm.Migrator) bool {
	return m.HasTable("core_file_blob") && m.HasTable("core_file") && !m.HasTable("core_file_upload") &&
		m.HasColumn("core_file", "blob_id") && m.HasColumn("core_file", "status") &&
		m.HasColumn("core_file", "mime_type") && m.HasColumn("core_file", "multipart_upload_id") &&
		m.HasColumn("core_file_blob", "content_hash") && m.HasColumn("core_file_blob", "storage_uri") &&
		m.HasColumn("core_file_blob", "app_id")
}

// 三张 staging 表的 DDL 与 golib 在 SQLite 上建出的目标表**逐字同形**（单行、反引号标识符）。
//
// 为什么必须单行：gorm 的 SQLite 方言（ncruces/gormlite）会解析 sqlite_master 里的建表 SQL
// 来判断列类型/长度/默认值，它的分词器把制表符也当引号分隔符——多行缩进的 DDL 会被解析成
// 空列集合，随后 filestore.Migrate 的 AutoMigrate 误以为列全变了而重建表（还会撞 NOT NULL）。
// 写成 gorm 自己生成的同形单行 DDL，`filestore.Migrate` 对目标三表才是真正的幂等补齐。
const v46BlobTableDDL = "CREATE TABLE `core_file_blob_v46` (`id` varchar(36),`created_at` datetime NOT NULL,`content_hash` varchar(64) NOT NULL,`size` integer NOT NULL DEFAULT 0,`mime_type` varchar(128) NOT NULL DEFAULT \"\",`storage_uri` varchar(512) NOT NULL,PRIMARY KEY (`id`))"

const v46FileTableDDL = "CREATE TABLE `core_file_v46` (`id` varchar(36),`created_at` datetime,`updated_at` datetime,`deleted_at` datetime,`app_id` varchar(64) NOT NULL DEFAULT \"\",`blob_id` varchar(36) NOT NULL DEFAULT \"\",`name` varchar(256) NOT NULL DEFAULT \"\",`scene` varchar(64) NOT NULL DEFAULT \"\",PRIMARY KEY (`id`))"

const v46UploadTableDDL = "CREATE TABLE `core_file_upload_v46` (`id` varchar(36),`created_at` datetime,`updated_at` datetime,`deleted_at` datetime,`app_id` varchar(64) NOT NULL DEFAULT \"\",`file_id` varchar(36),`mode` varchar(32) NOT NULL DEFAULT \"\",`status` varchar(32) NOT NULL DEFAULT \"uploading\",`name` varchar(256) NOT NULL DEFAULT \"\",`scene` varchar(64) NOT NULL DEFAULT \"\",`expected_hash` char(64),`expected_size` bigint,`storage_uri` varchar(512) NOT NULL DEFAULT \"\",`multipart_upload_id` varchar(512) NOT NULL DEFAULT \"\",`expires_at` datetime NOT NULL,`completed_at` datetime,PRIMARY KEY (`id`))"

// migrateV46 执行两表 → 三表转换与数据回填。
func migrateV46(ctx context.Context, tx *gorm.DB, s *Store) error {
	db := tx.WithContext(ctx)
	m := db.Migrator()
	hasBlob := m.HasTable("core_file_blob")
	hasFile := m.HasTable("core_file")
	hasUpload := m.HasTable("core_file_upload")

	if !hasBlob && !hasFile && !hasUpload {
		// 全新库：filestore 表尚未建，由随后 attachmentstore.Migrate → filestore.Migrate 建三表。
		return nil
	}
	if hasBlob && hasFile && hasUpload && filestoreTargetSchemaV46(m) {
		// 已是 v1.43.7 三表（幂等 / 测试或工具已建目标 schema）。
		return nil
	}
	if !isLegacyTwoTableV46(m) {
		return fmt.Errorf("v46: filestore schema 形态无法识别（既不是 v1.43.5 两表 core_file/core_file_blob，也不是 v1.43.7 三表）；拒绝自动转换，请先按 filestore 离线迁移说明修复")
	}

	var oldBlobs []oldBlobV46
	if err := db.Table("core_file_blob").Find(&oldBlobs).Error; err != nil {
		return fmt.Errorf("v46: 读取旧 core_file_blob: %w", err)
	}
	var oldFiles []oldFileV46
	if err := db.Table("core_file").Find(&oldFiles).Error; err != nil {
		return fmt.Errorf("v46: 读取旧 core_file: %w", err)
	}

	blobByID := make(map[string]oldBlobV46, len(oldBlobs))
	for _, b := range oldBlobs {
		blobByID[b.ID] = b
	}
	baseDir := s.attachmentBaseDir
	if baseDir == "" && s.path != "" && s.path != ":memory:" {
		// 默认布局：`<MATE_HOME>/mate.db` 与 `<MATE_HOME>/attachments` 同级。
		baseDir = filepath.Join(filepath.Dir(s.path), "attachments")
	}

	digests := make(map[string]objectDigestV46, len(oldBlobs)) // 旧 BlobID → 实际内容摘要
	completed := make([]oldFileV46, 0, len(oldFiles))
	inFlight := 0
	for _, f := range oldFiles {
		if f.Status != "completed" {
			inFlight++
			continue
		}
		b, ok := blobByID[f.BlobID]
		if !ok {
			return fmt.Errorf("v46: 旧 core_file %s 引用的 core_file_blob %s 不存在（悬挂引用，拒绝迁移；请先修复或按 filestore 离线迁移说明处理）", f.ID, f.BlobID)
		}
		if _, seen := digests[f.BlobID]; !seen {
			d, err := digestOldObjectV46(baseDir, b.StorageURI)
			if err != nil {
				// 回读失败：旧哈希是 64 位十六进制 SHA-256 时按旧元数据兜底（并 WARN），否则拒绝。
				if !isSHA256HexV46(b.ContentHash) {
					return fmt.Errorf("v46: 回读旧对象失败（blob=%s storage_uri=%q）: %v；且旧 content_hash 不是 SHA-256，无法安全回填", b.ID, b.StorageURI, err)
				}
				hash := strings.ToLower(strings.TrimSpace(b.ContentHash))
				d = objectDigestV46{Hash: hash, Size: b.Size, Mime: "", Actual: false}
				glog.Warnw(ctx, "filestore v46 迁移：旧对象不可读，按旧库已校验的 SHA-256 元数据回填",
					"blob", b.ID, "file", f.ID, "storage_uri", b.StorageURI, "err", err)
			}
			digests[f.BlobID] = d
		}
		completed = append(completed, f)
	}

	// 按实际 SHA-256 分组（旧实现可能存了非标准指纹，不能按旧 content_hash 合并）。
	type blobGroup struct {
		hash  string
		blobs []oldBlobV46
		files []oldFileV46
	}
	groups := map[string]*blobGroup{}
	for _, f := range completed {
		h := digests[f.BlobID].Hash
		g := groups[h]
		if g == nil {
			g = &blobGroup{hash: h}
			groups[h] = g
		}
		g.files = append(g.files, f)
	}
	for blobID := range digests {
		h := digests[blobID].Hash
		groups[h].blobs = append(groups[h].blobs, blobByID[blobID])
	}

	// 主记录 = 最早创建、同时间按 ID 排序；同组 File 的 blob_id 全部改指主记录。
	blobMapping := make(map[string]string, len(digests))
	newBlobs := make([]newBlobV46, 0, len(groups))
	uriOwner := make(map[string]string, len(groups)) // storage_uri → hash，挡不同内容共享同一对象地址
	hashKeys := make([]string, 0, len(groups))
	for h := range groups {
		hashKeys = append(hashKeys, h)
	}
	sort.Strings(hashKeys)
	for _, h := range hashKeys {
		g := groups[h]
		sortOldBlobsV46(g.blobs)
		canon := g.blobs[0]
		d := digests[canon.ID]
		if !d.Actual {
			// 主记录对象不可读（走旧哈希兜底）时，若同组另有已回读的对象，用它的实际大小/MIME。
			for _, b := range g.blobs {
				if alt := digests[b.ID]; alt.Actual {
					d = alt
					break
				}
			}
		}
		mime := d.Mime
		if mime == "" {
			// 回读兜底路径没有实际 MIME：取同组最早 File 的 mime_type（旧库记录值），再无则 octet-stream。
			sortOldFilesV46(g.files)
			mime = strings.TrimSpace(g.files[0].MimeType)
			if mime == "" {
				mime = "application/octet-stream"
			}
		}
		if prev, dup := uriOwner[canon.StorageURI]; dup && prev != h {
			return fmt.Errorf("v46: 不同内容（%s 与 %s）共用同一个 storage_uri %q，无法建立全局唯一 Blob；拒绝迁移", prev, h, canon.StorageURI)
		}
		uriOwner[canon.StorageURI] = h
		createdAt := time.Time{}
		if canon.CreatedAt != nil {
			createdAt = *canon.CreatedAt
		}
		newBlobs = append(newBlobs, newBlobV46{
			ID:          canon.ID,
			CreatedAt:   createdAt,
			ContentHash: h,
			Size:        d.Size,
			MimeType:    mime,
			StorageURI:  canon.StorageURI,
		})
		for _, b := range g.blobs {
			blobMapping[b.ID] = canon.ID
		}
	}

	newFiles := make([]oldFileV46, 0, len(completed))
	for _, f := range completed {
		mapped := blobMapping[f.BlobID]
		if mapped == "" {
			return fmt.Errorf("v46: 旧 core_file %s 的 blob_id %s 未得到映射（内部错误，拒绝迁移）", f.ID, f.BlobID)
		}
		f.BlobID = mapped
		newFiles = append(newFiles, f)
	}

	if inFlight > 0 {
		glog.Warnw(ctx, "filestore v46 迁移：旧库存在未完成的上传记录，按 golib 迁移口径不迁移（切换后需重新发起）", "count", inFlight)
	}
	if unref := len(oldBlobs) - len(digests); unref > 0 {
		glog.Warnw(ctx, "filestore v46 迁移：旧库存在未被已完成 File 引用的 core_file_blob，按 golib 迁移口径不迁移", "count", unref)
	}

	// DDL：建 staging → 灌数据 → 对账 → 删旧表 → 改名 → 建索引（全部在同一事务）。
	for _, stmt := range []string{
		v46BlobTableDDL,
		v46FileTableDDL,
		v46UploadTableDDL,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("v46: 建 staging 表失败: %w（%s）", err, stmt)
		}
	}
	for _, b := range newBlobs {
		if err := db.Exec(`INSERT INTO core_file_blob_v46 (id, created_at, content_hash, size, mime_type, storage_uri)
			VALUES (?, ?, ?, ?, ?, ?)`,
			b.ID, b.CreatedAt, b.ContentHash, b.Size, b.MimeType, b.StorageURI).Error; err != nil {
			return fmt.Errorf("v46: 写 core_file_blob staging 失败（id=%s）: %w", b.ID, err)
		}
	}
	for _, f := range newFiles {
		if err := db.Exec(`INSERT INTO core_file_v46 (id, created_at, updated_at, deleted_at, app_id, blob_id, name, scene)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			f.ID, timePtrV46(f.CreatedAt), timePtrV46(f.UpdatedAt), timePtrV46(f.DeletedAt),
			f.AppID, f.BlobID, f.Name, f.Scene).Error; err != nil {
			return fmt.Errorf("v46: 写 core_file staging 失败（id=%s）: %w", f.ID, err)
		}
	}

	// 对账：行数必须与计划一致（漏写/多写都在切换前拦下）。
	var blobCount, fileCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM core_file_blob_v46`).Scan(&blobCount).Error; err != nil {
		return fmt.Errorf("v46: 对账 core_file_blob staging: %w", err)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM core_file_v46`).Scan(&fileCount).Error; err != nil {
		return fmt.Errorf("v46: 对账 core_file staging: %w", err)
	}
	if int(blobCount) != len(newBlobs) || int(fileCount) != len(newFiles) {
		return fmt.Errorf("v46: staging 行数不符（blob=%d/%d file=%d/%d），拒绝切换", blobCount, len(newBlobs), fileCount, len(newFiles))
	}

	for _, stmt := range []string{
		`DROP TABLE core_file`,
		`DROP TABLE core_file_blob`,
		`ALTER TABLE core_file_blob_v46 RENAME TO core_file_blob`,
		`ALTER TABLE core_file_v46 RENAME TO core_file`,
		`ALTER TABLE core_file_upload_v46 RENAME TO core_file_upload`,
		`CREATE UNIQUE INDEX uk_core_file_blob_content_hash ON core_file_blob(content_hash)`,
		`CREATE UNIQUE INDEX uk_core_file_blob_storage_uri ON core_file_blob(storage_uri)`,
		`CREATE INDEX idx_core_file_deleted_at ON core_file(deleted_at)`,
		`CREATE INDEX idx_core_file_blob_id ON core_file(blob_id)`,
		`CREATE UNIQUE INDEX uk_core_file_upload_file_id ON core_file_upload(file_id)`,
		`CREATE INDEX idx_core_file_upload_status_expires_at ON core_file_upload(status, expires_at)`,
		`CREATE INDEX idx_core_file_upload_deleted_at ON core_file_upload(deleted_at)`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("v46: 切换三表失败: %w（%s）", err, stmt)
		}
	}
	return nil
}

func timePtrV46(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

func isSHA256HexV46(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// digestOldObjectV46 按 storage_uri 回读本地对象字节，计算实际 SHA-256 / 大小 / MIME。
//
// 本地驱动布局：`<baseDir>/data/<bucket>/<key>`（与 golib storage/driver/local 及
// attachmentstore.ReadPath 同一布局）。非本地 scheme（本仓只用 local）无法在离线迁移里
// 回读，返回错误由调用方按兜底规则处理。
func digestOldObjectV46(baseDir, storageURI string) (objectDigestV46, error) {
	if strings.TrimSpace(baseDir) == "" {
		return objectDigestV46{}, fmt.Errorf("附件根目录未知（未配置且库文件不在默认布局）")
	}
	scheme, bucket, key, err := storage.ParseURI(storageURI)
	if err != nil {
		return objectDigestV46{}, fmt.Errorf("解析 storage_uri 失败: %w", err)
	}
	if scheme != storage.SchemeFile {
		return objectDigestV46{}, fmt.Errorf("不支持的存储 scheme %q（迁移只回读本地驱动对象）", scheme)
	}
	if bucket == "" || key == "" {
		return objectDigestV46{}, fmt.Errorf("storage_uri 缺少 bucket/key")
	}
	path := filepath.Join(baseDir, "data", bucket, filepath.FromSlash(key))
	f, err := os.Open(path)
	if err != nil {
		return objectDigestV46{}, err
	}
	defer func() { _ = f.Close() }()
	if fi, statErr := f.Stat(); statErr != nil {
		return objectDigestV46{}, statErr
	} else if fi.IsDir() {
		return objectDigestV46{}, fmt.Errorf("对象路径是目录: %s", path)
	}

	h := sha256.New()
	buf := make([]byte, 32*1024)
	sniff := make([]byte, 0, 512)
	var size int64
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			size += int64(n)
			if len(sniff) < 512 {
				take := 512 - len(sniff)
				if n < take {
					take = n
				}
				sniff = append(sniff, buf[:take]...)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return objectDigestV46{}, rerr
		}
	}
	mime := "application/octet-stream"
	if size > 0 {
		mime = http.DetectContentType(sniff)
	}
	return objectDigestV46{
		Hash:   hex.EncodeToString(h.Sum(nil)),
		Size:   size,
		Mime:   mime,
		Actual: true,
	}, nil
}

func sortOldBlobsV46(blobs []oldBlobV46) {
	sort.Slice(blobs, func(i, j int) bool {
		a, b := blobs[i], blobs[j]
		at, bt := time.Time{}, time.Time{}
		if a.CreatedAt != nil {
			at = *a.CreatedAt
		}
		if b.CreatedAt != nil {
			bt = *b.CreatedAt
		}
		if !at.Equal(bt) {
			return at.Before(bt)
		}
		return a.ID < b.ID
	})
}

func sortOldFilesV46(files []oldFileV46) {
	sort.Slice(files, func(i, j int) bool {
		a, b := files[i], files[j]
		at, bt := time.Time{}, time.Time{}
		if a.CreatedAt != nil {
			at = *a.CreatedAt
		}
		if b.CreatedAt != nil {
			bt = *b.CreatedAt
		}
		if !at.Equal(bt) {
			return at.Before(bt)
		}
		return a.ID < b.ID
	})
}
