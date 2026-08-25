package frontend

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/xml"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/pkg/errors"

	"github.com/usememos/memos/internal/profile"
	"github.com/usememos/memos/server/auth"
	"github.com/usememos/memos/store"
)

//go:embed dist/*
var embeddedFiles embed.FS

const (
	frontendHTMLCacheControl        = "no-cache, no-store, must-revalidate"
	frontendStaticAssetCacheControl = "public, max-age=3600"
	frontendHashedAssetCacheControl = "public, max-age=2592000, immutable"
)

// BootstrapJSONFunc produces the boot-critical API data inlined into the
// document, keyed by whether the request carried a session cookie.
type BootstrapJSONFunc func(ctx context.Context, hasSession bool) ([]byte, error)

type FrontendService struct {
	Profile   *profile.Profile
	Store     *store.Store
	Bootstrap BootstrapJSONFunc
}

func NewFrontendService(profile *profile.Profile, store *store.Store, bootstrap BootstrapJSONFunc) *FrontendService {
	return &FrontendService{
		Profile:   profile,
		Store:     store,
		Bootstrap: bootstrap,
	}
}

func (s *FrontendService) Serve(_ context.Context, e *echo.Echo) {
	frontendFS := getFileSystem("dist")
	skipper := func(c *echo.Context) bool {
		requestPath := c.Request().URL.Path
		// Document paths are handled by the SPA fallback after routing, so a
		// registered route (health checks, RPC endpoints) always wins over the
		// static copy of index.html.
		if shouldSkipFrontendStatic(requestPath) || shouldServeFrontendHTML(requestPath) {
			return true
		}

		setFrontendCacheHeaders(c, requestPath)
		return false
	}

	e.Use(precompressedAssetMiddleware(frontendFS))

	// Route to serve the frontend static assets.
	e.Use(middleware.StaticWithConfig(middleware.StaticConfig{
		Filesystem: frontendFS,
		Skipper:    skipper,
	}))

	e.Use(s.spaFallbackMiddleware(frontendFS))
	s.registerRoutes(e)
}

// serveBootstrappedHTML writes the SPA document with the boot-critical API
// data inlined as a script, so the client renders without spending its first
// network round trips refetching data the server already had when it sent the
// page. It reports false when the payload cannot be built, in which case the
// caller serves the plain document and the client falls back to fetching.
func (s *FrontendService) serveBootstrappedHTML(c *echo.Context, frontendFS fs.FS) (bool, error) {
	if s.Bootstrap == nil {
		return false, nil
	}
	request := c.Request()
	hasSession := false
	if cookie, err := request.Cookie(auth.RefreshTokenCookieName); err == nil && cookie.Value != "" {
		hasSession = true
	}
	payload, err := s.Bootstrap(request.Context(), hasSession)
	if err != nil {
		//nolint:nilerr // A failed payload build falls back to the plain document; the client fetches instead.
		return false, nil
	}
	document, err := fs.ReadFile(frontendFS, "index.html")
	if err != nil {
		//nolint:nilerr // Without a readable document the plain FileFS fallback reports the real error.
		return false, nil
	}
	injected := injectBootstrapScript(document, payload)
	if injected == nil {
		return false, nil
	}

	header := c.Response().Header()
	header.Add(echo.HeaderVary, echo.HeaderAcceptEncoding)
	if acceptsEncoding(request.Header.Get(echo.HeaderAcceptEncoding), "gzip") {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := writer.Write(injected); err == nil && writer.Close() == nil {
			header.Set(echo.HeaderContentEncoding, "gzip")
			return true, c.Blob(http.StatusOK, echo.MIMETextHTMLCharsetUTF8, compressed.Bytes())
		}
	}
	return true, c.Blob(http.StatusOK, echo.MIMETextHTMLCharsetUTF8, injected)
}

// injectBootstrapScript places the payload on a global read once by the app's
// boot path, just before the closing head tag. Script-breaking characters in
// the JSON are escaped so user-influenced setting values cannot terminate the
// inline script early.
func injectBootstrapScript(document, payload []byte) []byte {
	const headClose = "</head>"
	index := bytes.Index(document, []byte(headClose))
	if index < 0 {
		return nil
	}
	escaped := bytes.ReplaceAll(payload, []byte("<"), []byte("\\u003c"))
	escaped = bytes.ReplaceAll(escaped, []byte(">"), []byte("\\u003e"))
	escaped = bytes.ReplaceAll(escaped, []byte("&"), []byte("\\u0026"))

	var out bytes.Buffer
	out.Grow(len(document) + len(escaped) + 64)
	out.Write(document[:index])
	out.WriteString(`<script>window.__MEMOS_BOOTSTRAP__=`)
	out.Write(escaped)
	out.WriteString(`;</script>`)
	out.Write(document[index:])
	return out.Bytes()
}

// precompressedEncodings lists the encodings the build step may have emitted
// as sibling files, in server preference order.
var precompressedEncodings = []struct {
	name      string
	extension string
}{
	{"br", ".br"},
	{"gzip", ".gz"},
}

// precompressedAssetMiddleware serves the build-time compressed sibling of a
// frontend file (for example assets/app.js.br for assets/app.js) when the
// client accepts that encoding, so large static responses do not go out raw
// and are not recompressed on every request.
func precompressedAssetMiddleware(frontendFS fs.FS) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			request := c.Request()
			if request.Method != http.MethodGet && request.Method != http.MethodHead {
				return next(c)
			}
			requestPath := request.URL.Path
			// Document paths are owned by the SPA fallback after routing; this
			// middleware only accelerates real static files.
			if shouldSkipFrontendStatic(requestPath) || shouldServeFrontendHTML(requestPath) {
				return next(c)
			}

			filePath := strings.TrimPrefix(path.Clean(requestPath), "/")
			if filePath == "" || filePath == "." {
				return next(c)
			}

			acceptedEncodings := request.Header.Get("Accept-Encoding")
			for _, encoding := range precompressedEncodings {
				if !acceptsEncoding(acceptedEncodings, encoding.name) {
					continue
				}
				compressed, err := fs.ReadFile(frontendFS, filePath+encoding.extension)
				if err != nil {
					continue
				}

				setFrontendCacheHeaders(c, requestPath)
				header := c.Response().Header()
				header.Set(echo.HeaderContentEncoding, encoding.name)
				header.Add(echo.HeaderVary, echo.HeaderAcceptEncoding)
				contentType := mime.TypeByExtension(path.Ext(filePath))
				if contentType == "" {
					contentType = echo.MIMEOctetStream
				}
				return c.Blob(http.StatusOK, contentType, compressed)
			}
			return next(c)
		}
	}
}

// acceptsEncoding reports whether the Accept-Encoding header value lists the
// given encoding without disqualifying it with q=0.
func acceptsEncoding(headerValue, encoding string) bool {
	for token := range strings.SplitSeq(headerValue, ",") {
		name, quality, hasQuality := strings.Cut(strings.TrimSpace(token), ";")
		if !strings.EqualFold(strings.TrimSpace(name), encoding) {
			continue
		}
		if hasQuality && strings.TrimSpace(quality) == "q=0" {
			return false
		}
		return true
	}
	return false
}

func (s *FrontendService) spaFallbackMiddleware(frontendFS fs.FS) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			if err == nil {
				return nil
			}

			requestPath := c.Request().URL.Path
			if shouldSkipFrontendStatic(requestPath) || !shouldServeFrontendHTML(requestPath) || echo.StatusCode(err) != http.StatusNotFound {
				return err
			}

			setFrontendCacheHeaders(c, requestPath)
			if served, serveErr := s.serveBootstrappedHTML(c, frontendFS); served {
				return serveErr
			}
			return c.FileFS("index.html", frontendFS)
		}
	}
}

func shouldSkipFrontendStatic(requestPath string) bool {
	if requestPath == "/robots.txt" || requestPath == "/sitemap.xml" || strings.HasSuffix(requestPath, "/rss.xml") {
		return true
	}
	return hasPathPrefix(requestPath, "/api") ||
		hasPathPrefix(requestPath, "/file") ||
		requestPath == "/memos.api.v1" ||
		strings.HasPrefix(requestPath, "/memos.api.v1.")
}

func setFrontendCacheHeaders(c *echo.Context, requestPath string) {
	if shouldServeFrontendHTML(requestPath) {
		c.Response().Header().Set(echo.HeaderCacheControl, frontendHTMLCacheControl)
		c.Response().Header().Set("Pragma", "no-cache")
		c.Response().Header().Set("Expires", "0")
		return
	}

	cacheControl := frontendStaticAssetCacheControl
	if strings.HasPrefix(requestPath, "/assets/") {
		cacheControl = frontendHashedAssetCacheControl
	}
	c.Response().Header().Set(echo.HeaderCacheControl, cacheControl)
}

func shouldServeFrontendHTML(requestPath string) bool {
	return requestPath == "/" || requestPath == "/index.html" || path.Ext(requestPath) == ""
}

func hasPathPrefix(requestPath, prefix string) bool {
	return requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/")
}

func getFileSystem(path string) fs.FS {
	sub, err := fs.Sub(embeddedFiles, path)
	if err != nil {
		panic(err)
	}
	return sub
}

func (s *FrontendService) registerRoutes(e *echo.Echo) {
	e.GET("/robots.txt", s.getRobotsTXT)
	e.GET("/sitemap.xml", s.getSitemapXML)
}

func (s *FrontendService) getRobotsTXT(c *echo.Context) error {
	if err := s.requirePublicAccess(c.Request().Context()); err != nil {
		return err
	}
	instanceURL, err := normalizeInstanceURL(s.Profile.InstanceURL)
	if err != nil {
		return err
	}

	robotsTXT := strings.Join([]string{
		"User-agent: *",
		"Allow: /",
		"Host: " + instanceURL,
		"Sitemap: " + instanceURL + "/sitemap.xml",
	}, "\n")
	return c.String(http.StatusOK, robotsTXT)
}

func (s *FrontendService) getSitemapXML(c *echo.Context) error {
	if err := s.requirePublicAccess(c.Request().Context()); err != nil {
		return err
	}
	instanceURL, err := normalizeInstanceURL(s.Profile.InstanceURL)
	if err != nil {
		return err
	}

	normal := store.Normal
	memos, err := s.Store.ListMemos(c.Request().Context(), &store.FindMemo{
		RowStatus:       &normal,
		VisibilityList:  []store.Visibility{store.Public},
		Access:          &store.MemoAccessScope{AllowPublic: true},
		ExcludeComments: true,
	})
	if err != nil {
		return errors.Wrap(err, "failed to list public memos for sitemap")
	}
	// The set of public memo URLs changes with audience updates. Require
	// revalidation so a revoked URL is not retained by an intermediary cache.
	c.Response().Header().Set(echo.HeaderCacheControl, "public, no-cache")

	urls := make([]sitemapURL, 0, len(memos))
	for _, memo := range memos {
		urls = append(urls, sitemapURL{
			Loc: instanceURL + "/memos/" + memo.UID,
		})
	}

	return c.XML(http.StatusOK, sitemapURLSet{
		XMLNS: sitemapXMLNamespace,
		URLs:  urls,
	})
}

func (s *FrontendService) requirePublicAccess(ctx context.Context) error {
	allowsAnonymous, err := s.Store.AllowsAnonymousAccess(ctx)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to get instance access policy").Wrap(err)
	}
	if !allowsAnonymous {
		return echo.NewHTTPError(http.StatusNotFound, "public instance discovery is unavailable")
	}
	return nil
}

func normalizeInstanceURL(instanceURL string) (string, error) {
	instanceURL = strings.TrimRight(instanceURL, "/")
	if instanceURL == "" {
		return "", echo.NewHTTPError(http.StatusNotFound, "instance URL is not configured")
	}
	return instanceURL, nil
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	XMLNS   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc string `xml:"loc"`
}

//nolint:revive
const sitemapXMLNamespace = "http://www.sitemaps.org/schemas/sitemap/0.9"
