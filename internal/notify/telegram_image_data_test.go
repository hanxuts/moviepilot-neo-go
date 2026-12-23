package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestTelegramClient_SendPureImageDataMultipartWithoutCaption(t *testing.T) {
	var (
		gotPath        string
		gotCaption     string
		gotFilename    string
		gotPhotoBytes  []byte
		gotContentType string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		mr, err := r.MultipartReader()
		if err != nil {
			t.Errorf("expected multipart upload, got err=%v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for {
			part, perr := mr.NextPart()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				t.Errorf("read part failed: %v", perr)
				break
			}
			data, _ := io.ReadAll(part)
			switch part.FormName() {
			case "caption":
				gotCaption = string(data)
			case "photo":
				gotFilename = part.FileName()
				gotPhotoBytes = data
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":7788}}`))
	}))
	defer srv.Close()

	cli := NewTelegramClient(TelegramConfig{
		Name:               "tg-photo-test",
		BotToken:           "123:TEST",
		DefaultChatID:      "99999",
		APIBaseURL:         srv.URL,
		RichMessageEnabled: true,
		DisablePolling:     true,
		HTTPClient:         srv.Client(),
	})

	msgID, err := cli.Send(context.Background(), domain.NotificationMessage{
		MType:      "插件",
		ImageData:  samplePNGBytes,
		ImageName:  "annual-emby-2026.png",
		ForcePlain: true,
	})
	if err != nil {
		t.Fatalf("Send pure ImageData failed: %v", err)
	}
	if msgID != "7788" {
		t.Fatalf("expected message_id 7788, got %q", msgID)
	}
	if !strings.HasSuffix(gotPath, "/sendPhoto") {
		t.Fatalf("expected /sendPhoto endpoint, got %q", gotPath)
	}
	if !strings.Contains(gotContentType, "multipart/form-data") {
		t.Fatalf("expected multipart/form-data, got %q", gotContentType)
	}
	if gotCaption != "" {
		t.Fatalf("expected empty caption for pure image push, got %q", gotCaption)
	}
	if gotFilename != "annual-emby-2026.png" {
		t.Fatalf("expected filename annual-emby-2026.png, got %q", gotFilename)
	}
	if len(gotPhotoBytes) != len(samplePNGBytes) {
		t.Fatalf("photo bytes mismatch: got=%d want=%d", len(gotPhotoBytes), len(samplePNGBytes))
	}
}
