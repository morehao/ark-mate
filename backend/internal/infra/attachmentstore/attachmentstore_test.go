package attachmentstore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/morehao/ark-mate/internal/infra/dbclient"
	_ "github.com/morehao/golib/glog/driver/zap"
)

// TestDeleteSoftDeletesFileOnly 钉住 golib v1.43.7 的 Delete 语义：
// 只软删 core_file（deleted_at 置位、filestore.Get 不再可见），**不回收**物理 blob；
// 同内容再次上传复用同一全局 Blob（core_file_blob 仍只有一行）；InspectBlob 把软删行算不可达。
func TestDeleteSoftDeletesFileOnly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mate.db")
	baseDir := filepath.Join(dir, "attachments")
	db, err := dbclient.Open(path)
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取 sql.DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := Migrate(db); err != nil {
		t.Fatalf("filestore.Migrate: %v", err)
	}
	st, err := New(db, Options{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("attachmentstore.New: %v", err)
	}

	data := []byte("soft delete keeps blob")
	f1, err := st.Upload(ctx, UploadRequest{Name: "a.txt", Reader: bytes.NewReader(data)})
	if err != nil {
		t.Fatalf("Upload f1: %v", err)
	}
	diskPath, err := diskPathForStorageURILocal(baseDir, f1.StorageURI)
	if err != nil {
		t.Fatalf("解析本地落盘路径: %v", err)
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("上传后对象应落盘: %v", err)
	}
	stat := InspectBlob(ctx, db, baseDir, f1.ID)
	if !stat.UploadRowFound || !stat.FileFound {
		t.Fatalf("删除前 InspectBlob 应可达: %+v", stat)
	}

	if err := st.Delete(ctx, f1.ID); err != nil {
		t.Fatalf("Delete f1: %v", err)
	}
	if _, err := st.Get(ctx, f1.ID); err == nil {
		t.Fatal("软删后 filestore.Get 应不可见")
	}
	// core_file 行仍在（软删），deleted_at 非空；core_file_blob 仍一行；物理对象仍在。
	var deletedAt *string
	if err := db.Raw(`SELECT deleted_at FROM core_file WHERE id = ?`, f1.ID).Row().Scan(&deletedAt); err != nil {
		t.Fatalf("读软删 core_file 行: %v", err)
	}
	if deletedAt == nil || *deletedAt == "" {
		t.Fatalf("core_file 行应保留且 deleted_at 非空，got %v", deletedAt)
	}
	var blobCount int
	if err := db.Raw(`SELECT COUNT(*) FROM core_file_blob`).Row().Scan(&blobCount); err != nil || blobCount != 1 {
		t.Fatalf("Delete 不应删 core_file_blob 行：n=%d err=%v", blobCount, err)
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("Delete 不应回收物理对象: %v", err)
	}
	if stat := InspectBlob(ctx, db, baseDir, f1.ID); stat.UploadRowFound {
		t.Fatalf("软删后的 File 在 InspectBlob 里应算不可达: %+v", stat)
	}

	// 同内容再次上传：新 File 复用同一全局 Blob（blob 仍 1 行），新 File 可读。
	f2, err := st.Upload(ctx, UploadRequest{Name: "b.txt", Reader: bytes.NewReader(data)})
	if err != nil {
		t.Fatalf("Upload f2: %v", err)
	}
	if f2.ID == f1.ID {
		t.Fatal("再次上传应产生新的 File 记录")
	}
	if f2.BlobID != f1.BlobID || f2.ContentHash != f1.ContentHash {
		t.Fatalf("同内容再次上传应复用全局 Blob: f1=%+v f2=%+v", f1, f2)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM core_file_blob`).Row().Scan(&blobCount); err != nil || blobCount != 1 {
		t.Fatalf("同内容再次上传后 core_file_blob 仍应 1 行：n=%d err=%v", blobCount, err)
	}
	if _, err := st.Get(ctx, f2.ID); err != nil {
		t.Fatalf("新 File 应可读: %v", err)
	}
}

// TestInspectBlobReportsMissingPhysicalObject：File 行在、磁盘对象不在 → UploadRowFound=true、
// FileFound=false（doctor 计入 unreadable）。
func TestInspectBlobReportsMissingPhysicalObject(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mate.db")
	baseDir := filepath.Join(dir, "attachments")
	db, err := dbclient.Open(path)
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取 sql.DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := Migrate(db); err != nil {
		t.Fatalf("filestore.Migrate: %v", err)
	}
	st, err := New(db, Options{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("attachmentstore.New: %v", err)
	}
	f, err := st.Upload(ctx, UploadRequest{Name: "a.txt", Reader: bytes.NewReader([]byte("gone"))})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	diskPath, err := diskPathForStorageURILocal(baseDir, f.StorageURI)
	if err != nil {
		t.Fatalf("解析本地落盘路径: %v", err)
	}
	if err := os.Remove(diskPath); err != nil {
		t.Fatalf("删物理对象: %v", err)
	}
	stat := InspectBlob(ctx, db, baseDir, f.ID)
	if !stat.UploadRowFound || stat.FileFound || stat.Error != nil {
		t.Fatalf("对象缺失应报 UploadRowFound=true/FileFound=false/Error=nil: %+v", stat)
	}
}
