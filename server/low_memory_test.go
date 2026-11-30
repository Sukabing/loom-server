package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newUploadTestHandler(t *testing.T, limit int64) (*Server, http.Handler, int64, loginResp) {
	t.Helper()
	t.Setenv("LOOM_ENV", "production")
	t.Setenv("LOOM_SECRET", "local-test-secret")
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := NewFileStore(filepath.Join(dir, "files"), limit)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: store, files: files, hub: NewHub()}
	handler := server.routes()
	key, _, uid, err := store.CreateAccessKey(t.Context(), "sender")
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"key":%q,"device_uuid":"load-test","device_fp":"load-test","platform":"linux"}`, key)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body)))
	var login loginResp
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &login) != nil || login.Token == "" {
		t.Fatalf("test login failed: HTTP %d", res.Code)
	}
	return server, handler, uid, login
}

type uploadData struct {
	fill  byte
	start time.Time
	total int
	rate  int
}

func (r *uploadData) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.fill
	}
	if r.rate > 0 {
		r.total += len(p)
		time.Sleep(time.Until(r.start.Add(time.Second * time.Duration(r.total) / time.Duration(r.rate))))
	}
	return len(p), nil
}

func uploadRequest(login loginResp, name string, size int64, data io.Reader) *http.Request {
	var framing bytes.Buffer
	form := multipart.NewWriter(&framing)
	_, _ = form.CreateFormFile("file", name)
	headerBytes := framing.Len()
	_ = form.Close()
	body := io.MultiReader(bytes.NewReader(framing.Bytes()[:headerBytes]), io.LimitReader(data, size),
		bytes.NewReader(framing.Bytes()[headerBytes:]))
	req := httptest.NewRequest(http.MethodPost, "/api/files", body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+login.Token)
	req.Header.Set("X-Device-Id", login.DeviceID)
	return req
}

func TestUploadLimitsWithoutNetwork(t *testing.T) {
	server, handler, _, login := newUploadTestHandler(t, 1<<20)
	run := func(req *http.Request, code int) *httptest.ResponseRecorder {
		t.Helper()
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != code {
			t.Fatalf("status = %d, want %d: %s", res.Code, code, res.Body)
		}
		return res
	}
	unauthenticated := uploadRequest(login, "file.bin", 32, &uploadData{})
	unauthenticated.Header.Del("Authorization")
	run(unauthenticated, http.StatusUnauthorized)

	run(uploadRequest(login, "file.bin", 2<<20, &uploadData{}), http.StatusRequestEntityTooLarge)
	knownLength := uploadRequest(login, "file.bin", 32, &uploadData{})
	knownLength.ContentLength = 2 << 20
	run(knownLength, http.StatusRequestEntityTooLarge)
	run(uploadRequest(login, "file.bin", (1<<20)+1, &uploadData{}), http.StatusRequestEntityTooLarge)
	for range cap(server.files.uploads) {
		server.files.uploads <- struct{}{}
	}
	busy := run(uploadRequest(login, "file.bin", 32, &uploadData{}), http.StatusServiceUnavailable)
	if busy.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	for range cap(server.files.uploads) {
		<-server.files.uploads
	}
	file := run(uploadRequest(login, "file.bin", 1<<20, &uploadData{}), http.StatusOK)
	var result struct{ File FileMeta }
	if err := json.Unmarshal(file.Body.Bytes(), &result); err != nil || result.File.Size != 1<<20 {
		t.Fatalf("invalid upload: %s", file.Body)
	}
	download := httptest.NewRequest(http.MethodGet, "/api/files/"+result.File.ID, nil)
	download.Header = uploadRequest(login, "", 0, &uploadData{}).Header
	if got := run(download, http.StatusOK).Body.Len(); got != 1<<20 {
		t.Fatalf("download size = %d", got)
	}
}

func TestLowMemoryChatLoad(t *testing.T) {
	if os.Getenv("LOOM_LOAD_TEST") != "1" {
		t.Skip("set LOOM_LOAD_TEST=1 to run the sustained chat and upload simulation")
	}
	server, handler, uid, login := newUploadTestHandler(t, 64<<20)
	_, _, peer, err := server.store.CreateAccessKey(t.Context(), "receiver")
	if err != nil {
		t.Fatal(err)
	}
	sender := &Client{srv: server, hub: server.hub, uid: uid, device: login.DeviceID, send: make(chan []byte, 16)}
	receiver := &Client{uid: peer, send: make(chan []byte, 16)}
	server.hub.add(receiver)
	cid := C2CID(uid, peer)
	const interval = 100 * time.Millisecond

	runChat := func(count int, prefix string) {
		t.Helper()
		latencies := make([]time.Duration, 0, count)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for seq := 1; seq <= count; seq++ {
			<-ticker.C
			start := time.Now()
			sender.dispatch(Frame{Cmd: CmdSend, Seq: int64(seq), Data: mustJSON(map[string]any{
				"cid": cid, "client_msg_id": fmt.Sprintf("%s-%d", prefix, seq), "content": "load test message",
			})})
			latencies = append(latencies, time.Since(start))
			for _, expected := range []struct {
				frames <-chan []byte
				cmd    int
			}{{sender.send, 2003}, {receiver.send, PushNewMessage}} {
				select {
				case raw := <-expected.frames:
					var frame Frame
					if err := json.Unmarshal(raw, &frame); err != nil || frame.Cmd != expected.cmd || frame.Code != 0 {
						t.Fatalf("invalid frame: %s", raw)
					}
				default:
					t.Fatalf("missing frame %d for %s/%d", expected.cmd, prefix, seq)
				}
			}
		}
		slices.Sort(latencies)
		t.Logf("%s: %d messages, p50=%s p95=%s p99=%s max=%s",
			prefix, count, latencies[(count*50-1)/100], latencies[(count*95-1)/100],
			latencies[(count*99-1)/100], latencies[count-1])
		if latencies[(count*95-1)/100] >= interval {
			t.Fatalf("%s p95 exceeded message interval", prefix)
		}
	}

	runChat(150, "baseline")
	var uploads sync.WaitGroup
	for worker := range 2 {
		uploads.Add(1)
		go func() {
			defer uploads.Done()
			for attempt := range 8 {
				data := &uploadData{fill: byte(worker*8 + attempt), start: time.Now(), rate: 4 << 20}
				res := httptest.NewRecorder()
				name := []string{"photo.png", "payload.bin"}[worker]
				handler.ServeHTTP(res, uploadRequest(login, name, 16<<20, data))
				if res.Code != http.StatusOK {
					t.Errorf("background upload %d/%d: HTTP %d %s", worker, attempt, res.Code, res.Body)
					return
				}
			}
		}()
	}
	defer uploads.Wait()
	runChat(300, "with-uploads")
	uploads.Wait()
	status, err := os.ReadFile("/proc/self/status")
	if err == nil {
		for line := range strings.SplitSeq(string(status), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				t.Log(line)
			}
		}
	}
	slog.Info("load simulation complete", "uploads", 16, "total_upload_mib", 256)
}
