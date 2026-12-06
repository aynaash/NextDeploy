// fake-metadata is a FAKE cloud metadata service for filming the SSRF episode.
//
// It imitates the shape of the AWS EC2 metadata endpoint (IMDSv1) and hands
// out credentials that are obviously not real. It binds to 127.0.0.1 only, so
// nothing outside this machine can reach it. 127.0.0.1:9999 stands in for
// 169.254.169.254:80, the address real cloud servers use.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

const addr = "127.0.0.1:9999" // localhost only, never 0.0.0.0

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /latest/meta-data/iam/security-credentials/", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("role list requested by %s", r.RemoteAddr)
		w.Header().Set("X-Demo", "fake metadata service")
		_, _ = w.Write([]byte("demo\n"))
	})
	mux.HandleFunc("GET /latest/meta-data/iam/security-credentials/demo", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("CREDENTIALS requested by %s (User-Agent %q)", r.RemoteAddr, r.UserAgent())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Demo", "fake metadata service")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]string{
			"Code":            "Success",
			"Type":            "AWS-HMAC",
			"AccessKeyId":     "FAKE-DEMO-KEY",
			"SecretAccessKey": "FAKE-DEMO-SECRET-this-is-not-a-real-key",
			"Token":           "FAKE-DEMO-TOKEN",
			"Expiration":      time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
			"Note":            "Fake values for a video demo. Nothing here works anywhere.",
		})
	})
	log.Printf("FAKE metadata service on http://%s (localhost only)", addr)
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
