package mediaartifact

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/shared/security"
)

func TestContainerFileGuardrails(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/v1/containers/cntr_test/files/cfile_redirect/content":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/v1/containers/cntr_test/files/cfile_large/content":
			w.Write([]byte("too many bytes"))
		default:
			t.Error("unexpected destination")
		}
	}))
	defer srv.Close()
	client := New(security.NewStrictOutboundPolicy(true))
	get := func(cid, fid string) error {
		_, err := client.DownloadContainerFile(t.Context(), srv.URL, "test", cid, fid, 4)
		return err
	}
	if get("cntr_test", "cfile_../x") == nil || get("cntr_a%2Fb", "cfile_test") == nil || calls.Load() != 0 {
		t.Fatal("unsafe ID")
	}
	if get("cntr_test", "cfile_redirect") == nil || calls.Load() != 1 {
		t.Fatal("redirect followed")
	}
	if !errors.Is(get("cntr_test", "cfile_large"), ErrResponseTooLarge) || calls.Load() != 2 {
		t.Fatal("size limit not enforced")
	}
}

func TestAnthropicFileDownload(t *testing.T) {
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test" || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
			t.Error("wrong file headers")
		}
		switch r.URL.Path {
		case "/gateway/v1/files/file_a":
			io.WriteString(w, `{"id":"file_a","filename":"a.txt","downloadable":true,"size_bytes":2}`)
		case "/gateway/v1/files/file_a/content":
			reads.Add(1)
			io.WriteString(w, "ok")
		case "/gateway/v1/files/file_b":
			io.WriteString(w, `{"id":"file_b","filename":"b.txt","downloadable":false,"size_bytes":2}`)
		case "/gateway/v1/files/file_c":
			http.Redirect(w, r, "/gateway/v1/files/file_a", http.StatusFound)
		default:
			t.Error("unexpected file request")
		}
	}))
	defer srv.Close()
	client := New(security.NewStrictOutboundPolicy(true))
	get := func(id string, limit int64) (string, []byte, error) {
		return client.DownloadAnthropicFile(t.Context(), srv.URL+"/gateway/v1", "test", id, limit)
	}
	if name, b, e := get("file_a", 2); e != nil || name != "a.txt" || string(b) != "ok" {
		t.Fatal("download failed", e)
	}
	for _, id := range []string{"file_b", "file_a/../b", "file_c", "file_%2f"} {
		if _, _, e := get(id, 20); e == nil {
			t.Fatal("unsafe request")
		}
	}
	if _, _, e := get("file_a", 1); e == nil || reads.Load() != 1 {
		t.Fatal("limit not enforced")
	}
}
