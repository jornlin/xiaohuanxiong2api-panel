package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

func TestProbeChatAndModelAccess(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("chat method = %s", r.Method)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
	})
	mux.HandleFunc("/model_catalog", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"categories":[{"type":"chat","models":[{"name":"raccoon-090dd3","tags":["general"]}]}]}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	up := New()
	up.SetAgentHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{
		UID: "u-1", AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}}
	if err := up.ProbeChat(a); err != nil {
		t.Fatalf("ProbeChat: %v", err)
	}
	if err := up.ProbeModelAccess(a); err != nil {
		t.Fatalf("ProbeModelAccess: %v", err)
	}
}
