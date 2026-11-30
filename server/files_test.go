package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func newFileStoreForTest(t *testing.T) *FileStore {
	t.Helper()
	fs, err := NewFileStore(filepath.Join(t.TempDir(), "files"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestFilePutAndDedup(t *testing.T) {
	fs := newFileStoreForTest(t)
	data := []byte("hello 富媒体")
	sum := md5.Sum(data)

	id1, m1, size1, err := fs.Put(bytes.NewReader(data), hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("首次上传失败: %v", err)
	}
	if size1 != int64(len(data)) {
		t.Fatalf("大小应为 %d，实际 %d", len(data), size1)
	}

	// 同内容再传：file_id 必须一样（内容寻址）
	id2, m2, _, err := fs.Put(bytes.NewReader(data), "")
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatalf("同内容应得到同一个 file_id：%s vs %s", id1, id2)
	}
	if m1 != m2 {
		t.Fatalf("md5 应一致：%s vs %s", m1, m2)
	}

	// 能读回来
	fh, err := fs.open(id1)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	defer fh.Close()
	got := make([]byte, len(data))
	if _, err := fh.Read(got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("读回的内容和写入不一致")
	}
}

func TestFileMD5Mismatch(t *testing.T) {
	fs := newFileStoreForTest(t)
	_, _, _, err := fs.Put(bytes.NewReader([]byte("abc")), "deadbeef")
	if err == nil {
		t.Fatal("md5 不匹配应该报错")
	}
}

func TestFileTooLarge(t *testing.T) {
	fs, _ := NewFileStore(filepath.Join(t.TempDir(), "f"), 16) // 上限 16 字节
	big := bytes.Repeat([]byte("x"), 100)
	if _, _, _, err := fs.Put(bytes.NewReader(big), ""); err != ErrFileTooLarge {
		t.Fatalf("超限应报 ErrFileTooLarge，实际: %v", err)
	}
}

func TestFilePathLayout(t *testing.T) {
	fs := newFileStoreForTest(t)
	// f_ABCD... → root/AB/CD/f_ABCD...
	p := fs.pathOf("f_ABCDEFGH12345678")
	if filepath.Base(p) != "f_ABCDEFGH12345678" {
		t.Fatalf("文件名不对: %s", p)
	}
	if !bytes.Contains([]byte(p), []byte("AB")) || !bytes.Contains([]byte(p), []byte("CD")) {
		t.Fatalf("应该按前 4 位分两级目录: %s", p)
	}
	// 短 id 不该 panic
	_ = fs.pathOf("f_12")
}

func TestFileMetaRoundTrip(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	fs := newFileStoreForTest(t)
	data := []byte("image-bytes")
	sum := md5.Sum(data)
	id, gotMD5, size, _ := fs.Put(bytes.NewReader(data), hex.EncodeToString(sum[:]))

	meta := &FileMeta{ID: id, MD5: gotMD5, Size: size, Mime: "image/png", Width: 100, Height: 200}
	if err := store.SaveFileMeta(ctx, meta); err != nil {
		t.Fatal(err)
	}

	// 按 md5+size 秒传查得到
	got, err := store.fileByMD5(ctx, gotMD5, size)
	if err != nil {
		t.Fatalf("秒传查询失败: %v", err)
	}
	if got.ID != id || got.Width != 100 || got.Height != 200 {
		t.Fatalf("元数据不对: %+v", got)
	}

	// 按 id 查得到
	got2, err := store.fileByID(ctx, id)
	if err != nil || got2.ID != id {
		t.Fatalf("按 id 查询失败: %v", err)
	}
}

func TestMessageContentValidation(t *testing.T) {
	if err := ValidateMessageContent(1, "  "); err == nil {
		t.Fatal("空文本应被拒")
	}
	if err := ValidateMessageContent(1, "hi"); err != nil {
		t.Fatalf("正常文本不该被拒: %v", err)
	}
	if err := ValidateMessageContent(2, `{"text":"没有文件"}`); err == nil {
		t.Fatal("图片消息缺 file_id 应被拒")
	}
	if err := ValidateMessageContent(2, `{"file_id":"f_ABC"}`); err != nil {
		t.Fatalf("带 file_id 应通过: %v", err)
	}
	// 表情消息：content 额外带 sticker 元数据，服务端只要求 file_id，
	// 未知字段原样保存，不该被拒（老客户端继续当普通图片显示）。
	sticker := `{"file_id":"f_0123456789abcdef","size":123,"name":"在听.gif","width":320,"height":320,"sticker":true,"sticker_name":"在听","sticker_desc":"侧耳倾听","at":[]}`
	if err := ValidateMessageContent(2, sticker); err != nil {
		t.Fatalf("表情 content（含 sticker 字段）应通过: %v", err)
	}
}

func TestGuessMime(t *testing.T) {
	cases := map[string]string{
		"a.jpg":         "image/jpeg",
		"a.PNG":         "image/png",
		"a.m4a":         "audio/mp4",
		"a.zip":         "application/zip",
		"a.unknown-ext": "application/octet-stream",
	}
	for name, want := range cases {
		if got := GuessMime(name); got != want {
			t.Fatalf("GuessMime(%q) = %q，期望 %q", name, got, want)
		}
	}
}

func TestFilePathCreatesDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "files")
	fs, _ := NewFileStore(root, 1<<20)
	if _, _, _, err := fs.Put(bytes.NewReader([]byte("x")), ""); err != nil {
		t.Fatal(err)
	}
	// 目录结构应该建出来了
	entries, _ := os.ReadDir(root)
	if len(entries) == 0 {
		t.Fatal("上传后根目录应该有子目录")
	}
}
