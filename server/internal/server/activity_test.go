package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/nlutsch/romsync/gen/romsync/v1"
	"google.golang.org/grpc/codes"
)

func TestDeviceActivityStreamsAndPersistence(t *testing.T) {
	f := setup(t, 1024)
	a := setupAdmin(t, f, 1024)
	ctx, id := f.enroll(t, pb.Profile_TVOS, true)
	watchCtx, cancel := context.WithCancel(ctx)
	stream, err := f.client.WatchCatalog(watchCtx, &pb.WatchCatalogRequest{})
	if err != nil {
		t.Fatal(err)
	}
	secondCtx, cancelSecond := context.WithCancel(ctx)
	second, err := f.client.WatchCatalog(secondCtx, &pb.WatchCatalogRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Recv(); err != nil {
		t.Fatal(err)
	}
	catalog, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	type view struct {
		Connected    bool          `json:"connected"`
		LastActivity *time.Time    `json:"last_activity"`
		Platforms    []string      `json:"platforms"`
		Events       []deviceEvent `json:"events"`
	}
	devices := decodeResponse[[]view](t, adminRequest(t, a, http.MethodGet, "/api/devices", ""), http.StatusOK)
	if len(devices) != 1 || !devices[0].Connected || devices[0].LastActivity == nil || len(devices[0].Platforms) != 1 || devices[0].Platforms[0] != "snes" {
		t.Fatalf("connected device: %+v", devices)
	}
	entry := catalog.Entries[0]
	download, err := f.client.DownloadFile(ctx, &pb.DownloadFileRequest{Id: entry.Id, Sha256: entry.Sha256})
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err = download.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	badDownload, err := f.client.DownloadFile(ctx, &pb.DownloadFileRequest{Id: entry.Id, Sha256: digest("wrong")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = badDownload.Recv()
	requireCode(t, err, codes.FailedPrecondition)
	revision, err := upload(t, f.client, ctx, []byte("save"), "")
	if err != nil {
		t.Fatal(err)
	}
	save, err := f.client.DownloadSave(ctx, &pb.DownloadSaveRequest{GameId: entry.Id, Revision: revision.Revision})
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err = save.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.s.activity.mu.Lock()
		streams := f.s.activity.devices[id].streams
		f.s.activity.mu.Unlock()
		if streams == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected one active stream, got %d", streams)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, connected, _ := f.s.deviceActivitySnapshot(id)
	if !connected {
		t.Fatal("second stream should keep device connected")
	}
	cancelSecond()
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, connected, failed := f.s.deviceActivitySnapshot(id)
		if failed {
			t.Fatal("activity storage failed")
		}
		if !connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("device stayed connected after stream cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	restarted, err := NewCachedContext(context.Background(), f.roms, f.state, 1024, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	activity, connected, failed := restarted.deviceActivitySnapshot(id)
	if connected || failed || activity.LastActivity.IsZero() || len(activity.Events) != 3 {
		t.Fatalf("reloaded activity: %+v, connected=%v failed=%v", activity, connected, failed)
	}
	for i, kind := range []string{"file_sent", "save_updated", "save_sent"} {
		if activity.Events[i].Kind != kind || activity.Events[i].Path != entry.Id {
			t.Fatalf("event %d: %+v", i, activity.Events[i])
		}
	}
}

func TestDeviceActivityLimitAndReadFailure(t *testing.T) {
	f := setup(t, 1024)
	_, id := f.enroll(t, pb.Profile_BATOCERA, true)
	for i := 0; i < activityLimit+2; i++ {
		f.s.recordDeviceEvent(id, "file_sent", fmt.Sprintf("snes/game-%d.rom", i), false)
	}

	activity, _, failed := f.s.deviceActivitySnapshot(id)
	if failed || len(activity.Events) != activityLimit || activity.Events[0].Path != "snes/game-2.rom" || activity.Events[activityLimit-1].Path != "snes/game-101.rom" {
		t.Fatalf("bounded history: %+v, failure=%v", activity.Events, failed)
	}
	other := digest("corrupt activity")
	name := filepath.Join(f.state, "activity", other+".json")
	if err := os.WriteFile(name, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	f.s.recordDeviceEvent(other, "file_sent", "snes/game.rom", false)
	_, _, failed = f.s.deviceActivitySnapshot(other)
	if !failed {
		t.Fatal("corrupt history was not reported")
	}
	data, err := os.ReadFile(name)
	if err != nil || string(data) != "{" {
		t.Fatalf("corrupt history was overwritten: %q, %v", data, err)
	}
}

func TestActivityWriteFailureDoesNotFailTransfer(t *testing.T) {
	f := setup(t, 1024)
	ctx, id := f.enroll(t, pb.Profile_TVOS, true)
	dir := filepath.Join(f.state, "activity")
	if err := os.Rename(dir, dir+"-unavailable"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(dir+"-unavailable", dir); err != nil {
			t.Error(err)
		}
	})
	var entry *pb.CatalogEntry
	for _, candidate := range f.s.catalog.Entries {
		if candidate.Id == "snes/game.rom" {
			entry = candidate
		}
	}
	if entry == nil {
		t.Fatal("missing test game")
	}
	stream, err := f.client.DownloadFile(ctx, &pb.DownloadFileRequest{Id: entry.Id, Sha256: entry.Sha256})
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err = stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("activity failure interrupted transfer: %v", err)
		}
	}
	activity, _, failed := f.s.deviceActivitySnapshot(id)
	if !failed || len(activity.Events) != 1 {
		t.Fatalf("activity failure not surfaced: %+v, failed=%v", activity, failed)
	}
}
