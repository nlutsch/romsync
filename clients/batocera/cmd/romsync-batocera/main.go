package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/nlutsch/romsync/clients/batocera"
	pb "github.com/nlutsch/romsync/gen/romsync/v1"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], slog.Default()); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		slog.Error("romsync-batocera stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, log *slog.Logger) error {
	command := "run"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		command, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	configPath := flags.String("config", batocera.DefaultConfigPath, "client config file")
	server := flags.String("server", "", "TLS gRPC server address (host:port), for enroll")
	name := flags.String("name", "", "device name, for enroll")
	romRoot := flags.String("rom-root", batocera.DefaultROMRoot, "Batocera ROM directory, for enroll")
	caFile := flags.String("ca", "", "optional PEM CA certificate, for enroll")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	switch command {
	case "enroll":
		if *server == "" {
			return errors.New("-server is required for enroll")
		}
		if *name == "" {
			hostname, err := os.Hostname()
			if err != nil {
				return fmt.Errorf("get device name: %w", err)
			}
			*name = hostname
		}
		id, err := batocera.Enroll(ctx, *configPath, *server, *name, *romRoot, *caFile)
		if err != nil {
			return err
		}
		fmt.Printf("Device %s registered and awaiting administrator approval.\n", id)
		fmt.Printf("Its token is stored in %s.\n", *configPath)
	case "run":
		if *server != "" || *name != "" || *caFile != "" || *romRoot != batocera.DefaultROMRoot {
			return errors.New("enrollment options are only valid with the enroll command")
		}
		config, err := batocera.LoadConfig(*configPath)
		if err != nil {
			return err
		}
		if _, err := os.Stat(config.ROMRoot); err != nil {
			return fmt.Errorf("ROM root: %w", err)
		}
		conn, err := batocera.Dial(config)
		if err != nil {
			return fmt.Errorf("create server connection: %w", err)
		}
		defer conn.Close()
		client, err := batocera.New(config, pb.NewRomSyncClient(conn), log)
		if err != nil {
			return err
		}
		defer client.Close()
		return client.Run(ctx)
	default:
		return fmt.Errorf("unknown command %q (enroll, run)", command)
	}
	return nil
}
