package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
)

func main() {
	port := flag.Int("port", 8080, "HTTP server port")
	vitePort := flag.Int("vite-port", 5173, "Vite dev server port (0 = production mode)")
	managed := flag.Bool("managed", false, "run under bridgectl web")
	flag.Parse()

	if *managed {
		if err := runManaged(*port); err != nil {
			slog.Error("managed web server failed", "err", err)
			os.Exit(1)
		}
		return
	}

	srv := newServer(*vitePort, os.Getenv("VITE_URL"))
	host := os.Getenv("WEB_HOST")
	addr := fmt.Sprintf("%s:%d", host, *port)
	slog.Info("starting web server", "addr", addr, "dev", *vitePort > 0)
	if err := http.ListenAndServe(addr, srv); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}
