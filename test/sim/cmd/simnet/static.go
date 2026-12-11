//go:build sim

package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net/http"
	"time"
)

const staticReadHeaderTimeout = 10 * time.Second

// runStatic serves -root over HTTPS. Every hostname the certificate covers
// shares the one tree, so api.github.com/repos/... and
// github.com/<owner>/<repo>/releases/download/... are just paths under it.
func runStatic(args []string, stderr io.Writer) error {
	flagSet := flag.NewFlagSet("static", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	listen := flagSet.String("listen", ":443", "HTTPS listen address")
	root := flagSet.String("root", "/srv", "directory to serve")
	certFile := flagSet.String("cert", "/certs/server.pem", "certificate (PEM)")
	keyFile := flagSet.String("key", "/certs/server-key.pem", "private key (PEM)")

	err := flagSet.Parse(args)
	if err != nil {
		return fmt.Errorf("static flags: %w", err)
	}

	files := http.FileServer(http.Dir(*root))
	handler := http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		writeLine(stderr, fmt.Sprintf("static: %s %s%s", req.Method, req.Host, req.URL.Path))
		files.ServeHTTP(writer, req)
	})

	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: staticReadHeaderTimeout,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}

	writeLine(stderr, fmt.Sprintf("static serving %s on %s", *root, *listen))

	err = server.ListenAndServeTLS(*certFile, *keyFile)
	if err != nil {
		return fmt.Errorf("static: %w", err)
	}

	return nil
}
