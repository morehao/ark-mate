package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/morehao/ark-mate/internal/infra/attachmentstore"
	"github.com/morehao/ark-mate/internal/persistence/store"
	_ "github.com/morehao/golib/glog/driver/zap"
	"github.com/morehao/golib/storage"
)

// TestCollectAttachmentDoctorFactsSoftDeleteSemantics 钉住 v1.43.7 的体检口径：
//   - orphan 附件对应的 File 已被软删（Delete 只软删 File、blob 保留）→ 不误报 missing；
//   - pending/linked 附件指向的 File 被软删 → 计入 missing（filestore.Get 确实读不到）；
//   - File 有效但物理对象缺失 → 计入 unreadable。
func TestCollectAttachmentDoctorFactsSoftDeleteSemantics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mate.db")
	baseDir := filepath.Join(dir, "attachments")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := attachmentstore.Migrate(st.DB()); err != nil {
		t.Fatalf("filestore.Migrate: %v", err)
	}
	blobs, err := attachmentstore.New(st.DB(), attachmentstore.Options{BaseDir: baseDir})
	if err != nil {
		t.Fatalf("attachmentstore.New: %v", err)
	}
	upload := func(name, content string) (id, hash string) {
		t.Helper()
		f, err := blobs.Upload(ctx, attachmentstore.UploadRequest{Name: name, Reader: strings.NewReader(content)})
		if err != nil {
			t.Fatalf("Upload %s: %v", name, err)
		}
		return f.ID, f.ContentHash
	}
	insert := func(attID, uploadID, state string) {
		t.Helper()
		// 用裸 SQL 造附件行（不走 store.InsertAttachment：archtest G2 钉住 attachments 的
		// 唯一业务写入入口是 svcattachment.Upload，测试夹具也不得出现第二调用点）。
		if err := st.DB().Exec(`INSERT INTO attachments
			(id, upload_id, session_id, name, mime_type, size_bytes, sha256, kind, state, created_at)
			VALUES (?, ?, '', ?, 'text/plain; charset=utf-8', 1, 'h', 'document', ?, ?)`,
			attID, uploadID, attID+".txt", state, time.Now().UTC().Format(time.RFC3339Nano)).Error; err != nil {
			t.Fatalf("insert attachment %s: %v", attID, err)
		}
	}

	// a1：正常 pending（File 有效、对象可读）。
	f1, _ := upload("a1.txt", "a")
	insert("att_ok", f1, "pending")
	// a2：linked 但 File 被软删 → 对 filestore 不可见，应计 missing。
	f2, _ := upload("a2.txt", "b")
	insert("att_linked_soft_deleted", f2, "linked")
	if err := blobs.Delete(ctx, f2); err != nil {
		t.Fatalf("软删 f2: %v", err)
	}
	// a3：orphan（清扫终态）对应 File 已软删 → 只计 orphan，不算 missing。
	f3, _ := upload("a3.txt", "c")
	insert("att_orphan", f3, "orphan")
	if err := blobs.Delete(ctx, f3); err != nil {
		t.Fatalf("软删 f3: %v", err)
	}
	// a4：pending 且 File 有效，但物理对象被删 → 计 unreadable。
	f4, _ := upload("a4.txt", "d")
	insert("att_unreadable", f4, "pending")
	detail, err := blobs.Get(ctx, f4)
	if err != nil {
		t.Fatalf("Get f4: %v", err)
	}
	scheme, bucket, key, err := storage.ParseURI(detail.StorageURI)
	if err != nil || scheme != storage.SchemeFile {
		t.Fatalf("解析 f4 storage_uri: scheme=%q bucket=%q key=%q err=%v", scheme, bucket, key, err)
	}
	diskPath := filepath.Join(baseDir, "data", bucket, filepath.FromSlash(key))
	if err := os.Remove(diskPath); err != nil {
		t.Fatalf("删 f4 物理对象: %v", err)
	}

	facts := CollectAttachmentDoctorFacts(ctx, st, baseDir)
	if facts.Total != 4 || facts.Pending != 2 || facts.Linked != 1 || facts.Orphan != 1 {
		t.Fatalf("分组计数不符: %+v", facts)
	}
	if facts.Missing != 1 {
		t.Fatalf("只有 linked 但 File 已软删的 1 条应计 missing（orphan 不误报），got missing=%d (%+v)", facts.Missing, facts)
	}
	if facts.Unreadable != 1 {
		t.Fatalf("物理对象缺失的 1 条应计 unreadable，got unreadable=%d (%+v)", facts.Unreadable, facts)
	}
	if facts.Note != "" {
		t.Fatalf("采集过程不应有 Note，got %q", facts.Note)
	}
}
