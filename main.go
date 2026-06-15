package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
)

type blob struct {
	content   []byte
	digest    string
	mediaType string
}

type registry struct {
	layer    *blob
	config   *blob
	manifest *blob
	blobs    map[string]*blob
	stallPct float64
}

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(h[:])
}

func newRegistry() *registry {
	rng := rand.New(rand.NewSource(42))

	// Layer: tar.gz with a single 3MB file of deterministic random data
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	payload := make([]byte, 3*1024*1024)
	rng.Read(payload)
	tw.WriteHeader(&tar.Header{
		Name: "data.bin",
		Mode: 0644,
		Size: int64(len(payload)),
	})
	tw.Write(payload)
	tw.Close()

	diffID := digest(tarBuf.Bytes())

	var gzBuf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	io.Copy(gz, &tarBuf)
	gz.Close()

	layer := &blob{
		content:   gzBuf.Bytes(),
		digest:    digest(gzBuf.Bytes()),
		mediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
	}

	// Config
	configJSON, _ := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{diffID},
		},
		"config": map[string]any{},
	})
	config := &blob{
		content:   configJSON,
		digest:    digest(configJSON),
		mediaType: "application/vnd.oci.image.config.v1+json",
	}

	// Manifest
	manifestJSON, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": config.mediaType,
			"digest":    config.digest,
			"size":      len(config.content),
		},
		"layers": []map[string]any{
			{
				"mediaType": layer.mediaType,
				"digest":    layer.digest,
				"size":      len(layer.content),
			},
		},
	})
	manifest := &blob{
		content:   manifestJSON,
		digest:    digest(manifestJSON),
		mediaType: "application/vnd.oci.image.manifest.v1+json",
	}

	blobs := map[string]*blob{
		layer.digest:  layer,
		config.digest: config,
	}

	return &registry{
		layer:    layer,
		config:   config,
		manifest: manifest,
		blobs:    blobs,
	}
}

func (reg *registry) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	log.Printf("%s %s", r.Method, path)

	if path == "/v2/" || path == "/v2" {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}"))
		return
	}

	if !strings.HasPrefix(path, "/v2/") {
		http.NotFound(w, r)
		return
	}

	rest := strings.TrimPrefix(path, "/v2/")

	if idx := strings.Index(rest, "/manifests/"); idx >= 0 {
		reference := rest[idx+len("/manifests/"):]
		reg.handleManifest(w, r, reference)
		return
	}

	if idx := strings.Index(rest, "/blobs/"); idx >= 0 {
		dgst := rest[idx+len("/blobs/"):]
		reg.handleBlob(w, r, dgst)
		return
	}

	http.NotFound(w, r)
}

func (reg *registry) handleManifest(w http.ResponseWriter, r *http.Request, reference string) {
	if reference != "latest" && reference != reg.manifest.digest {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", reg.manifest.mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(reg.manifest.content)))
	w.Header().Set("Docker-Content-Digest", reg.manifest.digest)

	if r.Method == http.MethodGet {
		w.Write(reg.manifest.content)
	}
}

func (reg *registry) handleBlob(w http.ResponseWriter, r *http.Request, dgst string) {
	b, ok := reg.blobs[dgst]
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b.content)))
	w.Header().Set("Docker-Content-Digest", b.digest)

	if r.Method != http.MethodGet {
		return
	}

	// Serve config and non-layer blobs normally
	if b.digest != reg.layer.digest {
		w.Write(b.content)
		return
	}

	// Layer blob: serve fully if stall-pct >= 1.0, otherwise stall
	if reg.stallPct >= 1.0 {
		w.Write(b.content)
		log.Printf("Layer served successfully (%d bytes)", len(b.content))
		return
	}

	reg.serveStallingBlob(w, r)
}

func (reg *registry) serveStallingBlob(w http.ResponseWriter, r *http.Request) {
	data := reg.layer.content
	total := len(data)
	stallAt := int(float64(total) * reg.stallPct)

	w.WriteHeader(http.StatusOK)

	chunkSize := 32 * 1024
	written := 0
	for written < stallAt {
		end := written + chunkSize
		if end > stallAt {
			end = stallAt
		}
		n, err := w.Write(data[written:end])
		written += n
		if err != nil {
			log.Printf("Client disconnected before stall: %v", err)
			return
		}
	}

	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	log.Printf("=== STALL BEGINS ===")
	log.Printf("  Sent %d / %d bytes (%.1f%%)", written, total, float64(written)/float64(total)*100)
	log.Printf("  Remaining: %d bytes — blocking forever (TCP keepalives active)", total-written)
	log.Printf("  Kill with: Ctrl+C or `kill %d`", os.Getpid())
	log.Printf("  Verify TCP state: ss -tnpi | grep %s", r.Host)

	// Block forever. Handler never returns.
	// TCP keepalives (default in ListenAndServe) keep the connection alive.
	// No WriteTimeout on the server, so Go won't close it.
	// This reproduces the CDN stall from skopeo#2878.
	select {}
}

func main() {
	port := flag.String("port", "5111", "port to listen on")
	stallPct := flag.Float64("stall-pct", 0.76, "fraction of layer to send before stalling (0.0-1.0)")
	flag.Parse()

	log.SetFlags(log.Ltime)

	reg := newRegistry()
	reg.stallPct = *stallPct

	if *stallPct >= 1.0 {
		log.Println("=== OCI Registry (success mode) ===")
	} else {
		log.Println("=== Stalling OCI Registry (skopeo#2878 reproducer) ===")
	}
	log.Printf("Image:    test/stall:latest")
	log.Printf("Manifest: %s (%d bytes)", reg.manifest.digest, len(reg.manifest.content))
	log.Printf("Config:   %s (%d bytes)", reg.config.digest, len(reg.config.content))
	log.Printf("Layer:    %s (%d bytes)", reg.layer.digest, len(reg.layer.content))
	if *stallPct >= 1.0 {
		log.Printf("Mode:     success (layer served in full)")
	} else {
		stallBytes := int(float64(len(reg.layer.content)) * *stallPct)
		log.Printf("Stall at: %.0f%% (%d / %d bytes)", *stallPct*100, stallBytes, len(reg.layer.content))
	}
	log.Println()
	log.Printf("Test with:")
	log.Printf("  skopeo copy --src-tls-verify=false docker://localhost:%s/test/stall:latest dir:/tmp/stall-output", *port)
	log.Println()

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", reg.handle)

	srv := &http.Server{
		Addr:    ":" + *port,
		Handler: mux,
	}

	log.Printf("Listening on :%s ...", *port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

