// A deployment that carries the terminal over a transport of its own.
//
// Config.ClientTransport names an ES module of this deployment. The page
// imports it and tries it first, before WebTransport and WebSocket, so a
// module that cannot connect falls back to sip's own transports. The module
// sees every byte of the session both ways, so sip loads it only when
// Config.PageAPI grants CapTransport.
//
// The module here is a fake server in the page, for the browser suite: it
// echoes what is typed. With ?fail in the URL it does not start, and the shell
// below answers over WebSocket.
//
//	go run ./examples/transport -p 7681
package main

import (
	"context"
	"embed"
	"flag"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Gaurav-Gosain/sip"
)

//go:embed assets
var assets embed.FS

func main() {
	port := flag.String("p", "7681", "Port to listen on")
	flag.Parse()

	files, err := fs.Sub(assets, "assets")
	if err != nil {
		log.Fatal(err)
	}

	cfg := sip.DefaultConfig()
	cfg.Port = *port
	cfg.StaticFS = files
	cfg.ClientTransport = "static/echo-transport.js"
	cfg.PageAPI.Grant = []sip.Capability{sip.CapTransport}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := sip.NewServer(cfg).ServeCommand(ctx, "sh", nil, ""); err != nil {
		log.Fatal(err)
	}
}
