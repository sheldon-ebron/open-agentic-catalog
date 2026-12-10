package web

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAssetEncodingNegotiation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		headers []string
		gzip    bool
		plain   bool
	}{
		{name: "absent", plain: true},
		{name: "empty", headers: []string{""}, plain: true},
		{name: "browser", headers: []string{"gzip, deflate, br, zstd"}, gzip: true, plain: true},
		{name: "weighted", headers: []string{"GZIP; Q=0.25"}, gzip: true, plain: true},
		{name: "identity higher", headers: []string{"gzip;q=0.5, identity;q=1.000"}, plain: true},
		{name: "gzip higher", headers: []string{"identity;q=0.8", "gzip;q=1"}, gzip: true, plain: true},
		{name: "gzip on tie", headers: []string{"identity;q=0.1,gzip;q=0.1"}, gzip: true, plain: true},
		{name: "explicit refusal", headers: []string{"*;q=1, gzip;q=0.000"}, plain: true},
		{name: "confirmed refusal on repeat", headers: []string{"gzip", "gzip;q=0"}, plain: true},
		{name: "wildcard selects gzip", headers: []string{"*;q=0.2"}, gzip: true, plain: true},
		{name: "wildcard refusal", headers: []string{"*;q=0"}},
		{name: "explicit gzip overrides wildcard", headers: []string{"*;q=0,gzip"}, gzip: true},
		{name: "explicit identity overrides wildcard", headers: []string{"*;q=0,identity"}, plain: true},
		{name: "identity refused", headers: []string{"gzip,identity;q=0"}, gzip: true},
		{name: "unknown coding", headers: []string{"br"}, plain: true},
		{name: "unknown coding only", headers: []string{"identity;q=0, br"}},
		{name: "invalid parameter", headers: []string{"gzip;level=0"}, plain: true},
		{name: "invalid weight", headers: []string{"gzip;q=NaN"}, plain: true},
		{name: "invalid fractional digit", headers: []string{"gzip;q=0.X"}, plain: true},
		{name: "invalid precision", headers: []string{"gzip;q=0.9999"}, plain: true},
		{name: "invalid weight above one", headers: []string{"gzip;q=1.001"}, plain: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if compressed, plain := assetEncodings(test.headers); compressed != test.gzip || plain != test.plain {
				t.Fatalf("gzip preference %t, identity admissible %t", compressed, plain)
			}
		})
	}
}

func TestDirectHostGzipAssets(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"", "/nested"} {
		t.Run("deployment"+base, func(t *testing.T) {
			c := fixtureConfig(t, "https://api.example.test")
			c.BasePath = base
			const script = "/assets/app-AbCdEf01.js"
			const style = "/assets/style-AbCdEf02.css"
			const missingCopy = "/assets/missing-copy-AbCdEf03.js"
			const orphan = "/assets/orphan-AbCdEf04.js"
			const private = "/encoded/gzip" + script + ".gz"
			const image = "/assets/brand-AbCdEf05.svg"
			const emptyCopy = "/assets/empty-copy-AbCdEf06.js"
			const tiny = "/assets/tiny-AbCdEf07.js"
			const tinyScript = "0;"
			js := strings.Repeat("/* catalog javascript */\n", 32)
			css := strings.Repeat(".catalog-card { display: grid; }\n", 32)
			compressedJS, compressedCSS := gzipAssetFixture(t, js), gzipAssetFixture(t, css)
			stamp := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
			for name, data := range map[string]string{
				script: js, style: css, missingCopy: js, image: "<svg/>", emptyCopy: js, tiny: tinyScript,
				private: compressedJS, "/encoded/gzip" + style + ".gz": compressedCSS,
				"/encoded/gzip" + orphan + ".gz":    compressedJS,
				"/encoded/gzip" + emptyCopy + ".gz": "",
				"/encoded/gzip" + tiny + ".gz":      gzipAssetFixture(t, tinyScript),
			} {
				file := filepath.Join(c.Assets, name)
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			s := directHost(t, c)
			for _, test := range []struct {
				name, method, asset, accept, byteRange, since string
				status, length                                int
				body, encoding, contentType, ranges, vary     string
			}{
				{name: "gzip script", asset: script, accept: "gzip", status: 200, length: len(compressedJS), body: compressedJS, encoding: "gzip", contentType: "javascript", ranges: "none", vary: "Accept-Encoding"},
				{name: "gzip stylesheet", asset: style, accept: "gzip", status: 200, length: len(compressedCSS), body: compressedCSS, encoding: "gzip", contentType: "text/css", ranges: "none", vary: "Accept-Encoding"},
				{name: "gzip head", method: "HEAD", asset: script, accept: "gzip", status: 200, length: len(compressedJS), encoding: "gzip", contentType: "javascript", ranges: "none", vary: "Accept-Encoding"},
				{name: "identity get", asset: script, status: 200, length: len(js), body: js, contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "identity head", method: "HEAD", asset: script, accept: "identity", status: 200, length: len(js), contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "gzip refused", asset: script, accept: "gzip;q=0", status: 200, length: len(js), body: js, contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "identity fallback", asset: missingCopy, accept: "gzip", status: 200, length: len(js), body: js, contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "gzip copy needed", asset: missingCopy, accept: "gzip, identity;q=0", status: 406, vary: "Accept-Encoding"},
				{name: "empty gzip copy falls back to identity", asset: emptyCopy, accept: "gzip", status: 200, length: len(js), body: js, contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "larger gzip copy falls back to identity", asset: tiny, accept: "gzip", status: 200, length: len(tinyScript), body: tinyScript, contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "larger gzip copy cannot satisfy gzip only", asset: tiny, accept: "gzip, identity;q=0", status: 406, vary: "Accept-Encoding"},
				{name: "both refused", asset: script, accept: "*;q=0", status: 406, vary: "Accept-Encoding"},
				{name: "gzip range returns whole file", asset: script, accept: "gzip", byteRange: "bytes=0-8,20-30", status: 200, length: len(compressedJS), body: compressedJS, encoding: "gzip", contentType: "javascript", ranges: "none", vary: "Accept-Encoding"},
				{name: "identity range", asset: script, accept: "identity", byteRange: "bytes=0-8", status: 206, length: 9, body: js[:9], contentType: "javascript", ranges: "bytes", vary: "Accept-Encoding"},
				{name: "gzip revalidation", asset: script, accept: "gzip", since: stamp.Format(http.TimeFormat), status: 304, vary: "Accept-Encoding"},
				{name: "identity revalidation", asset: script, accept: "identity", since: stamp.Format(http.TimeFormat), status: 304, vary: "Accept-Encoding"},
				{name: "image delivery", asset: image, accept: "gzip", status: 200, length: 6, body: "<svg/>", contentType: "image/svg+xml", ranges: "bytes"},
				{name: "sidecar path private", asset: private, accept: "gzip", status: 404},
				{name: "missing original", asset: orphan, accept: "gzip", status: 404},
				{name: "unsupported method", method: "POST", asset: script, accept: "gzip", status: 405},
				{name: "runtime config uses its own delivery", asset: "/runtime.json", accept: "gzip", status: 200},
			} {
				t.Run(test.name, func(t *testing.T) {
					method := test.method
					if method == "" {
						method = http.MethodGet
					}
					r := httptest.NewRequestWithContext(t.Context(), method, c.Origin+base+test.asset, nil)
					r.Header.Set("Accept-Encoding", test.accept)
					r.Header.Set("Range", test.byteRange)
					r.Header.Set("If-Modified-Since", test.since)
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					if w.Code != test.status || w.Header().Get("Vary") != test.vary || w.Header().Get("Content-Encoding") != test.encoding {
						t.Fatalf("status %d, encoding %q, vary %q", w.Code, w.Header().Get("Content-Encoding"), w.Header().Get("Vary"))
					}
					if w.Code >= 400 || test.asset == "/runtime.json" {
						if w.Header().Get("Cache-Control") != "no-store" {
							t.Fatal("unexpected cache policy outside successful static asset reads")
						}
						return
					}
					if w.Header().Get("Cache-Control") != immutableAssetCache || w.Body.String() != test.body || w.Header().Get("Accept-Ranges") != test.ranges {
						t.Fatal("unexpected cache policy, body or range advertisement")
					}
					if test.length > 0 && (w.Header().Get("Content-Length") != strconv.Itoa(test.length) || !strings.Contains(w.Header().Get("Content-Type"), test.contentType)) {
						t.Fatal("unexpected representation length or MIME type")
					}
				})
			}
		})
	}
}

func gzipAssetFixture(t *testing.T, data string) string {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}
