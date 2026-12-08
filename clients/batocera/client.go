package batocera

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	pb "github.com/nlutsch/romsync/gen/romsync/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

const (
	DefaultConfigPath = "/userdata/system/romsync-batocera/client.json"
	DefaultROMRoot    = "/userdata/roms"
	maxCatalogSize    = 32 << 20
	maxChunkSize      = 64 << 10
)

var platformID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type Config struct {
	Server   string `json:"server"`
	DeviceID string `json:"device_id"`
	Token    string `json:"token"`
	ROMRoot  string `json:"rom_root"`
	CAFile   string `json:"ca_file,omitempty"`
}

func LoadConfig(filename string) (Config, error) {
	file, err := os.Open(filename)
	if err != nil {
		return Config{}, err
	}
	defer file.Close()

	var config Config
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("read client config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, errors.New("client config must contain one JSON object")
	}
	if err := validateConfig(config); err != nil {
		return Config{}, err
	}
	return config, nil
}

func SaveConfig(filename string, config Config) (result error) {
	if err := validateConfig(config); err != nil {
		return err
	}
	directory := filepath.Dir(filename)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("create config temporary name: %w", err)
	}
	temporary := filepath.Join(directory, ".client-"+hex.EncodeToString(nonce)+".tmp")
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	defer func() {
		if err := os.Remove(temporary); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove temporary config: %w", err))
		}
	}()

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	writeErr := encoder.Encode(config)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write client config: %w", err)
	}
	if err := os.Rename(temporary, filename); err != nil {
		return fmt.Errorf("publish client config: %w", err)
	}
	if err := syncDirectory(directory); err != nil {
		return fmt.Errorf("sync config directory: %w", err)
	}
	return nil
}

func validateConfig(config Config) error {
	if config.Server == "" {
		return errors.New("server address is required")
	}
	if _, _, err := net.SplitHostPort(config.Server); err != nil {
		return fmt.Errorf("server address must be host:port: %w", err)
	}
	if config.DeviceID == "" || config.Token == "" {
		return errors.New("device ID and token are required")
	}
	deviceID, secret, ok := strings.Cut(config.Token, ".")
	if !ok || deviceID != config.DeviceID || len(config.Token) != 129 || !validHex(deviceID, 64) || !validHex(secret, 64) {
		return errors.New("invalid device token")
	}
	if config.ROMRoot == "" || !filepath.IsAbs(config.ROMRoot) {
		return errors.New("ROM root must be an absolute path")
	}
	return nil
}

func validHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func newConnection(server, caFile string) (*grpc.ClientConn, error) {
	if _, _, err := net.SplitHostPort(server); err != nil {
		return nil, fmt.Errorf("server address must be host:port: %w", err)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		data, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA certificate: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("CA file contains no valid certificates")
		}
		tlsConfig.RootCAs = roots
	}
	return grpc.NewClient(server,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxCatalogSize)),
	)
}

func Dial(config Config) (*grpc.ClientConn, error) {
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	return newConnection(config.Server, config.CAFile)
}

func Enroll(ctx context.Context, configPath, server, name, romRoot, caFile string) (string, error) {
	if name == "" {
		return "", errors.New("device name is required")
	}
	if romRoot == "" {
		romRoot = DefaultROMRoot
	}
	if !filepath.IsAbs(romRoot) {
		return "", errors.New("ROM root must be an absolute path")
	}
	if caFile != "" {
		absoluteCA, err := filepath.Abs(caFile)
		if err != nil {
			return "", fmt.Errorf("resolve CA certificate path: %w", err)
		}
		caFile = absoluteCA
	}
	info, err := os.Stat(romRoot)
	if err != nil {
		return "", fmt.Errorf("ROM root: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("ROM root must be a directory")
	}
	if _, err := os.Lstat(configPath); err == nil {
		return "", fmt.Errorf("client config already exists at %s; refusing to replace its token", configPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check client config: %w", err)
	}

	conn, err := newConnection(server, caFile)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	enrollment, err := pb.NewRomSyncClient(conn).RegisterDevice(requestCtx, &pb.RegisterDeviceRequest{
		Name:    name,
		Profile: pb.Profile_BATOCERA,
	}, grpc.WaitForReady(true))
	if err != nil {
		return "", fmt.Errorf("register Batocera device: %w", err)
	}
	config := Config{
		Server: server, DeviceID: enrollment.GetDeviceId(), Token: enrollment.GetToken(),
		ROMRoot: filepath.Clean(romRoot), CAFile: caFile,
	}
	if err := SaveConfig(configPath, config); err != nil {
		return enrollment.GetDeviceId(), fmt.Errorf("device %s was registered but saving its token failed: %w", enrollment.GetDeviceId(), err)
	}
	return enrollment.GetDeviceId(), nil
}

type Client struct {
	config Config
	log    *slog.Logger
	root   *os.Root
	api    pb.RomSyncClient
}

func New(config Config, api pb.RomSyncClient, log *slog.Logger) (*Client, error) {
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	if api == nil {
		return nil, errors.New("gRPC client is required")
	}
	if log == nil {
		log = slog.Default()
	}
	info, err := os.Stat(config.ROMRoot)
	if err != nil {
		return nil, fmt.Errorf("ROM root: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("ROM root must be a directory")
	}
	root, err := os.OpenRoot(config.ROMRoot)
	if err != nil {
		return nil, fmt.Errorf("open ROM root: %w", err)
	}
	return &Client{config: config, api: api, log: log, root: root}, nil
}

func (c *Client) Close() error { return c.root.Close() }

func (c *Client) Run(ctx context.Context) error {
	refreshRequests := make(chan struct{}, 1)
	go refreshLoop(ctx, refreshRequests, reloadEmulationStation, c.log)
	initialRefresh := true
	backoff := time.Second
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		streamCtx, cancel := context.WithCancel(ctx)
		stream, err := c.api.WatchCatalog(authorized(streamCtx, c.config.Token), &pb.WatchCatalogRequest{})
		if err == nil {
			for {
				catalog, recvErr := stream.Recv()
				if recvErr != nil {
					err = recvErr
					break
				}
				changed, syncErr := c.SyncCatalog(streamCtx, catalog)
				if changed || (syncErr == nil && initialRefresh) {
					select {
					case refreshRequests <- struct{}{}:
					default:
					}
				}
				if syncErr == nil {
					initialRefresh = false
				}
				if syncErr != nil {
					err = syncErr
					break
				}
				backoff = time.Second
			}
		}
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		c.log.Warn("catalog stream ended; reconnecting", "error", err)
		delay := jitter(backoff)
		if err := wait(ctx, delay); err != nil {
			return nil
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (c *Client) SyncCatalog(ctx context.Context, catalog *pb.Catalog) (bool, error) {
	if catalog == nil {
		return false, errors.New("server sent an empty catalog")
	}
	type destination struct {
		entry    *pb.CatalogEntry
		relative string
	}
	destinations := make([]destination, 0, len(catalog.Entries))
	targets := make(map[string]struct{}, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		relative, err := targetPath(entry)
		if err != nil {
			return false, err
		}
		if _, exists := targets[relative]; exists {
			return false, fmt.Errorf("catalog contains duplicate target %q", relative)
		}
		targets[relative] = struct{}{}
		destinations = append(destinations, destination{entry: entry, relative: relative})
	}
	changed := false
	for _, destination := range destinations {
		entry, relative := destination.entry, destination.relative
		matches, err := c.matches(relative, entry.Size, entry.Sha256)
		if err != nil {
			return changed, err
		}
		if matches {
			continue
		}
		if err := c.download(ctx, entry, relative); err != nil {
			return changed, fmt.Errorf("download %q: %w", entry.Id, err)
		}
		changed = true
		c.log.Info("installed catalog file", "id", entry.Id, "bytes", entry.Size)
	}
	return changed, nil
}

func targetPath(entry *pb.CatalogEntry) (string, error) {
	if entry == nil || !platformID.MatchString(entry.GetPlatform()) || entry.GetPlatform() == "romsync-data" {
		return "", errors.New("catalog entry has an invalid platform")
	}
	target := entry.GetTargetPath()
	if !fs.ValidPath(target) || target == "." || strings.Contains(target, `\`) || path.Clean(target) != target || entry.GetId() != path.Join(entry.GetPlatform(), target) {
		return "", fmt.Errorf("catalog entry %q has an unsafe path", entry.GetId())
	}
	switch entry.GetKind() {
	case "rom":
	case "metadata":
		if target != "gamelist.xml" {
			return "", fmt.Errorf("unsupported Batocera metadata target %q", target)
		}
	case "media":
		if !strings.HasPrefix(target, "media/batocera/") {
			return "", fmt.Errorf("unsupported Batocera media target %q", target)
		}
	default:
		return "", fmt.Errorf("unsupported catalog entry kind %q", entry.GetKind())
	}
	if entry.GetSize() < 0 || !validHex(entry.GetSha256(), 64) {
		return "", fmt.Errorf("catalog entry %q has invalid size or checksum", entry.GetId())
	}
	return path.Join(entry.GetPlatform(), target), nil
}

func (c *Client) matches(relative string, size int64, expected string) (bool, error) {
	file, err := c.root.Open(filepath.FromSlash(relative))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open local file %q: %w", relative, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("stat local file %q: %w", relative, err)
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return false, nil
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false, fmt.Errorf("hash local file %q: %w", relative, err)
	}
	return hex.EncodeToString(hash.Sum(nil)) == expected, nil
}

func (c *Client) download(ctx context.Context, entry *pb.CatalogEntry, relative string) (result error) {
	directory := filepath.Dir(filepath.FromSlash(relative))
	if err := c.root.MkdirAll(directory, 0755); err != nil {
		return fmt.Errorf("create destination directory: %w", err)
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("create temporary filename: %w", err)
	}
	temporary := filepath.Join(directory, ".romsync-"+hex.EncodeToString(nonce)+".part")
	file, err := c.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	defer func() {
		if err := c.root.Remove(temporary); err != nil && !errors.Is(err, fs.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove incomplete download: %w", err))
		}
	}()
	closed := false
	defer func() {
		if !closed {
			result = errors.Join(result, file.Close())
		}
	}()

	stream, err := c.api.DownloadFile(authorized(ctx, c.config.Token), &pb.DownloadFileRequest{
		Id: entry.GetId(), Sha256: entry.GetSha256(),
	}, grpc.WaitForReady(true))
	if err != nil {
		return err
	}
	hash := sha256.New()
	var size int64
	for {
		chunk, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return recvErr
		}
		if len(chunk.GetData()) > maxChunkSize {
			return fmt.Errorf("server sent a chunk larger than %d bytes", maxChunkSize)
		}
		if int64(len(chunk.GetData())) > entry.GetSize()-size {
			return errors.New("server sent more bytes than advertised")
		}
		n, writeErr := file.Write(chunk.GetData())
		if writeErr != nil {
			return writeErr
		}
		if n != len(chunk.GetData()) {
			return io.ErrShortWrite
		}
		_, _ = hash.Write(chunk.GetData())
		size += int64(n)
	}
	if size != entry.GetSize() || hex.EncodeToString(hash.Sum(nil)) != entry.GetSha256() {
		return errors.New("download size or SHA-256 does not match catalog")
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	closed = true
	if err := errors.Join(syncErr, closeErr); err != nil {
		return fmt.Errorf("flush downloaded file: %w", err)
	}
	if err := c.root.Rename(temporary, filepath.FromSlash(relative)); err != nil {
		return fmt.Errorf("install downloaded file: %w", err)
	}
	if err := syncRootDirectory(c.root, directory); err != nil {
		return fmt.Errorf("sync destination directory: %w", err)
	}
	return nil
}

func authorized(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func jitter(delay time.Duration) time.Duration {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return delay
	}
	value := uint64(0)
	for _, b := range random {
		value = value<<8 | uint64(b)
	}
	return delay/2 + time.Duration(value%uint64(delay/2+1))
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func syncDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func syncRootDirectory(root *os.Root, directory string) error {
	file, err := root.Open(directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func reloadEmulationStation(ctx context.Context) error {
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	return requestReload(ctx, client, "http://127.0.0.1:1234")
}

func requestReload(ctx context.Context, client *http.Client, baseURL string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/isIdle", nil)
	if err != nil {
		return fmt.Errorf("create EmulationStation idle request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("check whether EmulationStation is idle: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return fmt.Errorf("EmulationStation is not idle (HTTP %s)", response.Status)
	}
	var idle []bool
	err = json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&idle)
	closeErr := response.Body.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return fmt.Errorf("read EmulationStation idle response: %w", err)
	}
	if len(idle) != 1 || !idle[0] {
		return errors.New("EmulationStation is not idle")
	}
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/reloadgames", nil)
	if err != nil {
		return fmt.Errorf("create EmulationStation reload request: %w", err)
	}
	response, err = client.Do(request)
	if err != nil {
		return fmt.Errorf("request EmulationStation reload: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("EmulationStation reload returned HTTP %s", response.Status)
	}
	return nil
}

func refreshLoop(ctx context.Context, requests <-chan struct{}, reload func(context.Context) error, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
		}
		delay := time.Second
		for {
			if err := reload(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Warn("EmulationStation reload failed; retrying", "error", err, "retry_in", delay)
				if err := wait(ctx, delay); err != nil {
					return
				}
				delay = min(2*delay, 30*time.Second)
				continue
			}
			log.Info("requested EmulationStation game list reload")
			break
		}
	}
}
