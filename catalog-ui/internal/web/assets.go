package web

import (
	"io"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
)

const immutableAssetCache = "public, max-age=31536000, immutable"

// Match the hashed JavaScript and CSS emitted by the UI build's compression hook.
var compressibleAsset = regexp.MustCompile(`^assets/[A-Za-z0-9_.-]+-[A-Za-z0-9_-]{8}\.(js|css)$`)

// serveAsset serves regular build assets with immutable caching and no directory listing.
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, relative string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		problem(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	name := strings.TrimPrefix(relative, "/")
	if !fs.ValidPath(name) || strings.Contains(name, "/.") {
		problem(w, http.StatusNotFound, "not_found")
		return
	}
	info, err := fs.Stat(s.assets, name)
	if err != nil || !info.Mode().IsRegular() {
		problem(w, http.StatusNotFound, "not_found")
		return
	}
	if compressibleAsset.MatchString(name) {
		w.Header().Add("Vary", "Accept-Encoding")
		preferGzip, allowIdentity := assetEncodings(r.Header.Values("Accept-Encoding"))
		if preferGzip && s.serveGzipAsset(w, r, name, info.Size()) {
			return
		}
		if !allowIdentity {
			problem(w, http.StatusNotAcceptable, "not_acceptable")
			return
		}
	}
	w.Header().Set("Cache-Control", immutableAssetCache)
	assetRequest := r.Clone(r.Context())
	assetRequest.URL.Path = "/" + name
	http.FileServerFS(s.assets).ServeHTTP(w, assetRequest)
}

func (s *Server) serveGzipAsset(w http.ResponseWriter, r *http.Request, name string, originalSize int64) bool {
	file, err := s.assets.Open("encoded/gzip/" + name + ".gz")
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	content, seekable := file.(io.ReadSeeker)
	if err != nil || !seekable || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() >= originalSize {
		return false
	}
	w.Header().Set("Cache-Control", immutableAssetCache)
	request := r.Clone(r.Context())
	request.Header.Del("Range")
	request.Header.Del("If-Range")
	http.ServeContent(gzipAssetResponse{w}, request, path.Base(name), info.ModTime(), content)
	return true
}

type gzipAssetResponse struct{ http.ResponseWriter }

func (w gzipAssetResponse) WriteHeader(status int) {
	if status == http.StatusOK {
		// Let ServeContent compute the length from the seekable compressed file.
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Accept-Ranges", "none")
	}
	w.ResponseWriter.WriteHeader(status)
}

func assetEncodings(headers []string) (preferGzip, allowIdentity bool) {
	weights := map[string]int{}
	for _, line := range headers {
		for item := range strings.SplitSeq(line, ",") {
			name, params, hasParams := strings.Cut(item, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "gzip" && name != "identity" && name != "*" {
				continue
			}
			weight := 1000
			if hasParams {
				weight = encodingWeight(params)
			}
			if previous, repeated := weights[name]; repeated {
				weight = min(weight, previous)
			}
			weights[name] = weight
		}
	}
	gzipWeight, listedGzip := weights["gzip"]
	wildcard, hasWildcard := weights["*"]
	if !listedGzip {
		gzipWeight = wildcard
	}
	identity, listedIdentity := weights["identity"]
	if !listedIdentity {
		// Identity is the fallback unless a wildcard explicitly refuses it.
		return gzipWeight > 0, !hasWildcard || wildcard > 0
	}
	return gzipWeight > 0 && gzipWeight >= identity, identity > 0
}

func encodingWeight(param string) int {
	name, value, found := strings.Cut(param, "=")
	if !found || !strings.EqualFold(strings.TrimSpace(name), "q") {
		return 0
	}
	whole, decimal, _ := strings.Cut(strings.TrimSpace(value), ".")
	if (whole != "0" && whole != "1") || len(decimal) > 3 {
		return 0
	}
	weight := int(whole[0]-'0') * 1000
	place := 100
	for _, digit := range decimal {
		if digit < '0' || digit > '9' {
			return 0
		}
		weight += int(digit-'0') * place
		place /= 10
	}
	if weight > 1000 {
		return 0
	}
	return weight
}
