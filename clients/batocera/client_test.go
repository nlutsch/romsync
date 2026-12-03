package batocera

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/nlutsch/romsync/gen/romsync/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

type fileServer struct {
	pb.UnimplementedRomSyncServer
	data  []byte
	calls atomic.Int32
}

func (s *fileServer) DownloadFile(_ *pb.DownloadFileRequest, stream grpc.ServerStreamingServer[pb.FileChunk]) error {
	values, _ := metadata.FromIncomingContext(stream.Context())
	if len(values.Get("authorization")) != 1 || values.Get("authorization")[0] != "Bearer "+testToken {
		return errors.New("missing bearer token")
	}
	s.calls.Add(1)
	for offset := 0; offset < len(s.data); offset += 64 << 10 {
		end := min(offset+(64<<10), len(s.data))
		if err := stream.Send(&pb.FileChunk{Data: s.data[offset:end]}); err != nil {
			return err
		}
	}
	return nil
}

const testToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func setupClient(t *testing.T, data []byte) (*Client, *fileServer, string) {
	t.Helper()
	root := t.TempDir()
	server := &fileServer{data: data}
	listener := bufconnListen(t)
	rpc := grpc.NewServer()
	pb.RegisterRomSyncServer(rpc, server)
	go func() {
		if err := rpc.Serve(listener); err != nil {
			t.Errorf("serve test gRPC: %v", err)
		}
	}()
	conn, err := grpc.NewClient("passthrough:///batocera-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		rpc.Stop()
		listener.Close()
	})
	config := Config{Server: "localhost:443", DeviceID: strings.Split(testToken, ".")[0], Token: testToken, ROMRoot: root}
	client, err := New(config, pb.NewRomSyncClient(conn), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client, server, root
}

func bufconnListen(t *testing.T) *bufconn.Listener {
	t.Helper()
	return bufconn.Listen(1 << 20)
}

func catalogEntry(data []byte) *pb.CatalogEntry {
	sum := sha256.Sum256(data)
	return &pb.CatalogEntry{
		Id: "snes/game.sfc", Platform: "snes", TargetPath: "game.sfc", Kind: "rom",
		Size: int64(len(data)), Sha256: hex.EncodeToString(sum[:]),
	}
}

func TestSyncCatalogDownloadsVerifiedFilesAndSkipsMatches(t *testing.T) {
	data := []byte("verified ROM data")
	client, server, root := setupClient(t, data)
	catalog := &pb.Catalog{Entries: []*pb.CatalogEntry{catalogEntry(data)}}

	changed, err := client.SyncCatalog(context.Background(), catalog)
	if err != nil || !changed {
		t.Fatalf("first sync = %v, %v; want changed", changed, err)
	}
	installed, err := os.ReadFile(filepath.Join(root, "snes", "game.sfc"))
	if err != nil || string(installed) != string(data) {
		t.Fatalf("installed file = %q, %v", installed, err)
	}

	changed, err = client.SyncCatalog(context.Background(), catalog)
	if err != nil || changed || server.calls.Load() != 1 {
		t.Fatalf("second sync = %v, %v, downloads=%d; want unchanged and one download", changed, err, server.calls.Load())
	}
}

func TestSyncCatalogMapsBatoceraMetadataAndMedia(t *testing.T) {
	data := []byte("asset contents")
	client, _, root := setupClient(t, data)
	metadata := catalogEntry(data)
	metadata.Id = "snes/gamelist.xml"
	metadata.TargetPath = "gamelist.xml"
	metadata.Kind = "metadata"
	media := catalogEntry(data)
	media.Id = "snes/media/batocera/boxart/game.png"
	media.TargetPath = "media/batocera/boxart/game.png"
	media.Kind = "media"

	changed, err := client.SyncCatalog(context.Background(), &pb.Catalog{Entries: []*pb.CatalogEntry{metadata, media}})
	if err != nil || !changed {
		t.Fatalf("sync = %v, %v; want changed", changed, err)
	}
	for _, relative := range []string{
		"snes/gamelist.xml",
		"snes/media/batocera/boxart/game.png",
	} {
		installed, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative)))
		if err != nil || string(installed) != string(data) {
			t.Errorf("%s = %q, %v", relative, installed, err)
		}
	}
}

func TestSyncCatalogDoesNotReplaceFileWhenChecksumFails(t *testing.T) {
	old := []byte("keep existing data")
	received := []byte("incomplete")
	client, _, root := setupClient(t, received)
	filename := filepath.Join(root, "snes", "game.sfc")
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, old, 0644); err != nil {
		t.Fatal(err)
	}
	expected := catalogEntry([]byte("different catalog data"))

	_, err := client.SyncCatalog(context.Background(), &pb.Catalog{Entries: []*pb.CatalogEntry{expected}})
	if err == nil || !strings.Contains(err.Error(), "does not match catalog") {
		t.Fatalf("sync error = %v; want checksum error", err)
	}
	got, readErr := os.ReadFile(filename)
	if readErr != nil || string(got) != string(old) {
		t.Fatalf("existing file = %q, %v; want it preserved", got, readErr)
	}
	entries, err := os.ReadDir(filepath.Dir(filename))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(filename) {
		t.Fatalf("temporary download was not removed: %v", entries)
	}
}

func TestTargetPathRejectsUnsafeOrUnsupportedCatalogEntries(t *testing.T) {
	cases := []struct {
		name  string
		entry *pb.CatalogEntry
	}{
		{"traversal", &pb.CatalogEntry{Id: "../outside", Platform: "..", TargetPath: "outside", Kind: "rom", Sha256: strings.Repeat("a", 64)}},
		{"dot target", &pb.CatalogEntry{Id: "snes", Platform: "snes", TargetPath: ".", Kind: "rom", Sha256: strings.Repeat("a", 64)}},
		{"metadata", &pb.CatalogEntry{Id: "snes/miyoogamelist.xml", Platform: "snes", TargetPath: "miyoogamelist.xml", Kind: "metadata", Sha256: strings.Repeat("a", 64)}},
		{"media profile", &pb.CatalogEntry{Id: "snes/media/tvos/a.png", Platform: "snes", TargetPath: "media/tvos/a.png", Kind: "media", Sha256: strings.Repeat("a", 64)}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := targetPath(test.entry); err == nil {
				t.Fatal("targetPath accepted invalid entry")
			}
		})
	}
}

func TestSaveAndLoadConfigProtectsTokenFile(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "client.json")
	config := Config{
		Server: "grpc.example.com:443", DeviceID: strings.Split(testToken, ".")[0],
		Token: testToken, ROMRoot: "/userdata/roms",
	}
	if err := SaveConfig(filename, config); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(filename)
	if err != nil || loaded != config {
		t.Fatalf("loaded config = %+v, %v", loaded, err)
	}
	info, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("config permissions = %o; want 600", info.Mode().Perm())
	}
}

func TestWaitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v; want context cancellation", err)
	}
}

func TestRequestReload(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Path == "/isIdle" {
					_, _ = io.WriteString(w, "[true]")
					return
				}
				if r.URL.Path != "/reloadgames" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			err := requestReload(context.Background(), server.Client(), server.URL)
			if (err == nil) != (status == http.StatusOK) {
				t.Fatalf("reload error = %v for status %d", err, status)
			}
		})
	}
}

func TestRequestReloadWaitsUntilIdle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/isIdle" {
			t.Errorf("reload requested while busy: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "[false]")
	}))
	defer server.Close()
	if err := requestReload(context.Background(), server.Client(), server.URL); err == nil {
		t.Fatal("expected a busy EmulationStation error")
	}
}

func TestRefreshLoopRetriesFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	requests := make(chan struct{}, 1)
	var attempts atomic.Int32
	success := make(chan struct{})
	go refreshLoop(ctx, requests, func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("EmulationStation unavailable")
		}
		close(success)
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	requests <- struct{}{}
	select {
	case <-success:
		if attempts.Load() != 2 {
			t.Fatalf("reload attempts = %d; want 2", attempts.Load())
		}
	case <-ctx.Done():
		t.Fatal("reload was not retried")
	}
}
