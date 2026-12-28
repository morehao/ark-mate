package attachmentstore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/morehao/ark-mate/internal/infra/dbclient"
	"github.com/morehao/ark-mate/internal/persistence/model"
)

// fakeRows 内存版 RowPort（记下被置 orphan 的 id）。
type fakeRows struct {
	pending []model.AttachmentEntity
	orphan  []string
}

func (f *fakeRows) ListPendingAttachmentsBefore(_ context.Context, _ string) ([]model.AttachmentEntity, error) {
	return f.pending, nil
}
func (f *fakeRows) MarkAttachmentOrphan(_ context.Context, id string) error {
	f.orphan = append(f.orphan, id)
	return nil
}

// TestSweepOnceMarksOrphan sweepOnce 把超时 pending 置 orphan（blobs=nil 时只置状态）。
func TestSweepOnceMarksOrphan(t *testing.T) {
	rows := &fakeRows{pending: []model.AttachmentEntity{
		{ID: "att_1", UploadID: "upl_1"},
		{ID: "att_2", UploadID: "upl_2"},
	}}
	sw := NewSweeper(rows, nil, 24*time.Hour, time.Hour)
	sw.sweepOnce(context.Background())
	if len(rows.orphan) != 2 {
		t.Fatalf("应置 2 条 orphan，got %v", rows.orphan)
	}
}

// TestSweeperDisabledInterval 关闭的 sweeper 不启动后台循环，Stop 幂等。
func TestSweeperDisabledInterval(t *testing.T) {
	rows := &fakeRows{}
	sw := NewSweeper(rows, nil, 24*time.Hour, 0) // 0 = 关闭
	sw.Start(context.Background())
	sw.Stop() // 未启动也应立即返回
	if len(rows.orphan) != 0 {
		t.Fatalf("关闭状态不该扫任何东西")
	}
}

// TestSweepOnceSoftDeletesFileKeepsBlob 钉住 v1.43.7 的清扫预期：sweepOnce 置 orphan 后
// 调 filestore.Delete **只软删 File**——File 不可再读，但 blob 行与物理对象保留（不回收）。
func TestSweepOnceSoftDeletesFileKeepsBlob(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := dbclient.Open(filepath.Join(dir, "mate.db"))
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
	baseDir := filepath.Join(dir, "attachments")
	st, err := New(db, Options{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("attachmentstore.New: %v", err)
	}
	f, err := st.Upload(ctx, UploadRequest{Name: "a.txt", Reader: bytes.NewReader([]byte("sweep"))})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	diskPath, err := diskPathForStorageURILocal(baseDir, f.StorageURI)
	if err != nil {
		t.Fatalf("解析本地落盘路径: %v", err)
	}

	rows := &fakeRows{pending: []model.AttachmentEntity{{ID: "att_1", UploadID: f.ID}}}
	sw := NewSweeper(rows, st, 24*time.Hour, time.Hour)
	sw.sweepOnce(ctx)
	if len(rows.orphan) != 1 || rows.orphan[0] != "att_1" {
		t.Fatalf("应置 orphan att_1，got %v", rows.orphan)
	}
	if _, err := st.Get(ctx, f.ID); err == nil {
		t.Fatal("清扫后 File 记录应已软删（filestore.Get 不可见）")
	}
	var blobCount int
	if err := db.Raw(`SELECT COUNT(*) FROM core_file_blob`).Row().Scan(&blobCount); err != nil || blobCount != 1 {
		t.Fatalf("清扫不应删 blob 行：n=%d err=%v", blobCount, err)
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("清扫不应回收物理对象: %v", err)
	}
}
