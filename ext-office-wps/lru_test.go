package main

import (
	"fmt"
	"testing"
)

func TestWPSAdapter_BoundedLRUEviction(t *testing.T) {
	adapter, err := NewAdapter(Config{
		WPSEndpoint:     "https://wwo.wps.cn",
		AppID:           "app-1",
		AppSecret:       "secret-1234567890",
		CallbackBaseURL: "https://cb.example.com",
		AllowCustomBase: true,
		AllowPrivateVFS: true,
		MaxCachedFiles:  3,
		MaxCachedUsers:  2,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	for i := 1; i <= 5; i++ {
		_, err := adapter.createSession(WPSSessionInput{
			FileID:       fmt.Sprintf("file-%d", i),
			Filename:     fmt.Sprintf("doc-%d.docx", i),
			UserID:       fmt.Sprintf("user-%d", i),
			UserName:     fmt.Sprintf("User %d", i),
			Mode:         "view",
			VFSStreamURL: fmt.Sprintf("http://127.0.0.1:8080/api/v1/ext/vfs-stream/tkt-%d", i),
		})
		if err != nil {
			t.Fatalf("CreateSession(%d): %v", i, err)
		}
		// Touch file-1 on iteration 2 so it stays more recently used than file-2 when file-4 arrives.
		if i == 2 {
			if _, ok := adapter.getFileRecord("file-1"); !ok {
				t.Fatalf("expected file-1 to exist")
			}
		}
	}

	adapter.mu.RLock()
	fileCount := len(adapter.files)
	userCount := len(adapter.users)
	_, hasFile2 := adapter.files["file-2"]
	_, hasFile5 := adapter.files["file-5"]
	_, hasUser1 := adapter.users["user-1"]
	_, hasUser5 := adapter.users["user-5"]
	adapter.mu.RUnlock()

	if fileCount != 3 {
		t.Fatalf("expected files map bounded at 3, got %d", fileCount)
	}
	if userCount != 2 {
		t.Fatalf("expected users map bounded at 2, got %d", userCount)
	}
	if hasFile2 {
		t.Fatalf("expected oldest untouched file-2 to be evicted")
	}
	if !hasFile5 {
		t.Fatalf("expected newest file-5 to remain cached")
	}
	if hasUser1 || !hasUser5 {
		t.Fatalf("expected LRU user eviction (hasUser1=%v hasUser5=%v)", hasUser1, hasUser5)
	}
}
