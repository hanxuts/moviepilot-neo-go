package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestA02_QBittorrentNearCompleteProgressClampsTo9999AndNotCompleted(t *testing.T) {
	qb, err := NewQBittorrentClient(InstanceConfig{
		Name:    "qb-test",
		Type:    TypeQBittorrent,
		BaseURL: "http://127.0.0.1:18080",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 断种 stalledDL 原始进度 0.99995：严禁四舍五入进位成 100.0 或误判为 seeding/IsCompleted
	stalled := qb.rawToItem(qbRawTorrent{
		Hash:         "1111111111111111111111111111111111111111",
		Name:         "Sample.Movie.2025.2160p.WEB-DL",
		Progress:     0.99995,
		State:        "stalledDL",
		CompletionOn: 0,
		Size:         10 << 30,
	})
	if stalled.Progress != 99.99 {
		t.Fatalf("qB 0.99995 进度应钳位为 99.99，实际=%v", stalled.Progress)
	}
	if stalled.IsCompleted || !stalled.IsStalled || stalled.State != "stalled" {
		t.Fatalf("qB stalledDL 0.99995 绝不能误判为已完成或 seeding，实际=%+v", stalled)
	}

	// 即便历史 CompletionOn>0，只要当前 progress < 1.0 且处于 downloading/stalledDL，也不得误判完成
	reselected := qb.rawToItem(qbRawTorrent{
		Hash:         "2222222222222222222222222222222222222222",
		Name:         "Sample.Show.S01.2160p",
		Progress:     0.99996,
		State:        "stalledDL",
		CompletionOn: 1700000100,
		Size:         20 << 30,
	})
	if reselected.Progress != 99.99 || reselected.IsCompleted || reselected.State != "stalled" {
		t.Fatalf("qB 重选文件未下完时不应被 CompletionOn 误判为已完成，实际=%+v", reselected)
	}

	// 真实完成 progress=1.0 必须正常识别为 100.0 与 IsCompleted=true
	done := qb.rawToItem(qbRawTorrent{
		Hash:         "3333333333333333333333333333333333333333",
		Name:         "Sample.Movie.Done.2025",
		Progress:     1.0,
		State:        "uploading",
		CompletionOn: 1700000200,
		Size:         10 << 30,
	})
	if done.Progress != 100 || !done.IsCompleted || done.State != "seeding" {
		t.Fatalf("qB 真实完成 1.0 应为 100%% seeding，实际=%+v", done)
	}
}

func TestA02_TransmissionNearCompleteProgressClampsTo9999(t *testing.T) {
	tr, err := NewTransmissionClient(InstanceConfig{
		Name:    "tr-test",
		Type:    TypeTransmission,
		BaseURL: "http://127.0.0.1:19091",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	stalled := tr.rawToItem(trRawTorrent{
		HashString:    "4444444444444444444444444444444444444444",
		Name:          "Sample.Show.S01E01",
		Status:        4, // downloading
		PercentDone:   0.99995,
		TotalSize:     10000000,
		LeftUntilDone: 500,
		RateDownload:  0,
	})
	if stalled.Progress != 99.99 {
		t.Fatalf("Transmission 0.99995 进度应钳位为 99.99，实际=%v", stalled.Progress)
	}
	if stalled.IsCompleted || stalled.State != "stalled" {
		t.Fatalf("Transmission 未完成种子不应标记为已完成，实际=%+v", stalled)
	}

	done := tr.rawToItem(trRawTorrent{
		HashString:    "5555555555555555555555555555555555555555",
		Name:          "Sample.Show.S01E02",
		Status:        6, // seeding
		PercentDone:   1.0,
		TotalSize:     10000000,
		LeftUntilDone: 0,
	})
	if done.Progress != 100 || !done.IsCompleted || done.State != "seeding" {
		t.Fatalf("Transmission 真实完成应为 100%% seeding，实际=%+v", done)
	}

	// 单文件字节差 1 字节同样不得进位为 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": "success",
			"arguments": map[string]any{
				"torrents": []map[string]any{
					{
						"files": []map[string]any{
							{"name": "ep1.mkv", "length": int64(100000), "bytesCompleted": int64(99999)},
							{"name": "ep2.mkv", "length": int64(100000), "bytesCompleted": int64(100000)},
						},
						"fileStats": []map[string]any{
							{"wanted": true, "priority": 0},
							{"wanted": true, "priority": 0},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	trCli, err := NewTransmissionClient(InstanceConfig{
		Name:    "tr-files",
		Type:    TypeTransmission,
		BaseURL: srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	files, err := trCli.GetTorrentFiles(context.Background(), "4444444444444444444444444444444444444444")
	if err != nil {
		t.Fatalf("GetTorrentFiles failed: %v", err)
	}
	if len(files) != 2 || files[0].Progress != 99.99 || files[1].Progress != 100 {
		t.Fatalf("Transmission 单文件差 1 字节应钳位 99.99、完成文件应为 100，实际=%+v", files)
	}
}

func TestA02_RTorrentNearCompleteBytesAndWantedChunksNotCompleted(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(text, "<methodName>d.multicall2</methodName>"):
			// 总大小 100000 字节，已完成 99996 字节（0.99996），d.complete=0，dlRate=0（断种）
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>` +
				`<value><array><data>` +
				`<value><string>6666666666666666666666666666666666666666</string></value>` +
				`<value><string>Sample.Show.S01</string></value>` +
				`<value><i8>100000</i8></value>` +
				`<value><i8>99996</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>0</i4></value>` +
				`<value><string>/downloads</string></value>` +
				`<value><string>MOVIEPILOT</string></value>` +
				`<value><string></string></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><string>/downloads/Sample.Show.S01</string></value>` +
				`<value><i8>1700000000</i8></value>` +
				`</data></array></value>` +
				`</data></array></value></param></params></methodResponse>`))
		case strings.Contains(text, "<methodName>f.multicall</methodName>"):
			// E01 unwanted(priority=0)，E02 wanted(priority=1) 但 99996/100000 chunks（差 4 块未下完）
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>` +
				`<value><array><data><value><string>Show.S01E01.mkv</string></value><value><i8>50000</i8></value><value><i8>0</i8></value><value><i8>100000</i8></value><value><i4>0</i4></value></data></array></value>` +
				`<value><array><data><value><string>Show.S01E02.mkv</string></value><value><i8>50000</i8></value><value><i8>99996</i8></value><value><i8>100000</i8></value><value><i4>1</i4></value></data></array></value>` +
				`</data></array></value></param></params></methodResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-a02", Type: TypeRTorrent, BaseURL: srv.URL + "/RPC2"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	items, err := rt.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("ListTorrents failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expect 1 item, got=%d", len(items))
	}
	if items[0].Progress != 99.99 {
		t.Fatalf("rTorrent 99996/100000 进度应钳位为 99.99，实际=%v", items[0].Progress)
	}
	if items[0].IsCompleted || !items[0].IsStalled || items[0].State != "stalled" {
		t.Fatalf("rTorrent 差 4 块未下完的 Wanted 文件绝不能误判为已完成，实际=%+v", items[0])
	}
}
