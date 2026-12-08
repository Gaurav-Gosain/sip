package sip

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
	"github.com/muesli/termenv"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

//go:embed static/*
var staticFiles embed.FS

// warnStaleEmbed reports assets that differ between the binary's embedded
// copy and the working directory.
//
// Every asset the client runs is baked in by go:embed at build time, so
// editing static/ and restarting without rebuilding silently keeps serving
// the old bundle. That has already cost a debugging session: a keyboard fix
// was verified present in static/ghostty-web/ghostty-web.js while the server
// went on serving the previous build of it, so the fix appeared to do
// nothing and the investigation went looking for a second bug that did not
// exist.
//
// Only runs when static/ exists next to the process, which means a developer
// running from the source tree; an installed binary elsewhere stays quiet.
func warnStaleEmbed() {
	if fi, err := os.Stat("static"); err != nil || !fi.IsDir() {
		return
	}
	var stale []string
	err := fs.WalkDir(staticFiles, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		onDisk, err := os.ReadFile(p)
		if err != nil {
			return nil // not a mismatch: the file simply is not there
		}
		embedded, err := staticFiles.ReadFile(p)
		if err != nil {
			return nil
		}
		if !bytes.Equal(onDisk, embedded) {
			stale = append(stale, p)
		}
		return nil
	})
	if err != nil || len(stale) == 0 {
		return
	}
	logger.Warn("serving a STALE embedded bundle: static/ on disk differs from the binary; rebuild to pick the changes up",
		"files", strings.Join(stale, ", "),
		"count", len(stale),
	)
}

// Package-level logger
var logger *log.Logger

func init() {
	logger = newLogger(os.Stderr)
}

// newLogger builds the package logger around w.
//
// The log goes to files and journals as often as to a terminal, so it carries
// no colour. charmbracelet/log v0.4 takes a termenv.Profile here, and the zero
// value of that type is TrueColor, so passing 0 turned colour on.
func newLogger(w io.Writer) *log.Logger {
	l := log.NewWithOptions(w, log.Options{
		ReportTimestamp: true,
		Prefix:          "sip",
	})
	l.SetColorProfile(termenv.Ascii)
	return l
}

// httpServer is the internal HTTP server implementation.
type httpServer struct {
	config     Config
	handler    ProgramHandler
	cmdHandler *CommandHandler
	httpServer *http.Server
	wtServer   *webtransport.Server
	sessions   sync.Map
	connCount  int32
	certInfo   *CertInfo
	connectMW  []ConnectMiddleware

	// resolver looks up a bind host that is a name. Nil is
	// net.DefaultResolver, the resolver net.Listen uses.
	resolver hostResolver
	// listenHost is Config.Host resolved to one IP address, and bind is
	// its kind. Both listeners bind listenHost, and every check reads
	// bind. start (or validateConfig) sets them.
	listenHost string
	bind       bindKind

	// indexSeamWarn keeps the page-assembly complaint to one line.
	indexSeamWarn sync.Once

	customFont customFontState
}

func newHTTPServer(config Config, handler ProgramHandler) *httpServer {
	return &httpServer{
		config:  config,
		handler: handler,
	}
}

// closeAllSessions closes every session the server holds. Shutdown calls it.
func (s *httpServer) closeAllSessions() {
	s.sessions.Range(func(_, value any) bool {
		if sess, ok := value.(*cmdSession); ok {
			s.closeCmdSession(sess)
		} else if sess, ok := value.(*webSession); ok {
			s.closeSession(sess)
		}
		return true
	})
}

func (s *httpServer) start(ctx context.Context) error {
	// Resolve the bind host first, under the start context. validateConfig
	// then reads the result.
	if err := s.resolveBind(ctx); err != nil {
		return err
	}
	if err := s.resolveAutoTLS(); err != nil {
		return err
	}
	if err := s.validateConfig(); err != nil {
		return err
	}

	// Compose the layer-1 ConnectMiddleware chain. Built-ins (basic auth,
	// connection limit) appended last so they run innermost.
	// The Host check runs first, so a rebinding page is refused before any
	// other middleware sees the request.
	s.connectMW = nil
	if mw := s.hostGuard(); mw != nil {
		s.connectMW = append(s.connectMW, mw)
	}
	s.connectMW = append(s.connectMW, s.config.ConnectMiddleware...)
	if s.config.BasicUsername != "" || s.config.BasicPassword != "" {
		s.connectMW = append(s.connectMW, basicAuthMiddleware(s.config.BasicUsername, s.config.BasicPassword))
	}
	s.connectMW = append(s.connectMW, connLimitMiddleware(s))

	// Layer-2 SessionMiddleware: prepend idle timeout (no-op when 0).
	if s.config.IdleTimeout > 0 {
		s.config.SessionMiddleware = append(
			[]SessionMiddleware{idleTimeoutMiddleware(s.config.IdleTimeout)},
			s.config.SessionMiddleware...,
		)
	}

	httpPort := s.config.Port
	wtPortNum := 7682
	if p, err := strconv.Atoi(s.config.Port); err == nil {
		wtPortNum = p + 1
	}
	wtPort := strconv.Itoa(wtPortNum)

	// Both listeners bind the address the checks read, never the name:
	// a second lookup of the name could give another address.
	httpAddr := net.JoinHostPort(s.listenHost, httpPort)
	// Bind WebTransport to the same host as HTTP so the advertised wtUrl
	// (derived per-request from the client's Host header) is actually
	// reachable. Hardcoding 127.0.0.1 here left WT dead for any non-loopback
	// or hostname-based deployment.
	wtAddr := net.JoinHostPort(s.listenHost, wtPort)
	// The URL in the log keeps the host as typed.
	urlAddr := net.JoinHostPort(s.config.Host, httpPort)

	if err := s.configureCert(); err != nil {
		return err
	}

	httpMux := http.NewServeMux()
	httpMux.HandleFunc("/", s.handleIndex)
	httpMux.HandleFunc("/static/", s.authGate(s.handleStatic))
	httpMux.HandleFunc("/ws", s.handleWebSocket)
	httpMux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	// A deployment's own URLs. They go on before sip's favicon default so a
	// route that supplies an icon simply takes the pattern; validateConfig
	// has already refused every other path sip needs.
	//
	// ServeMux panics on a pattern that conflicts with one already there, so
	// the loop turns that into a refusal to start that names the pattern. An
	// exact-match check cannot see every conflict a wildcard can make, and a
	// panic during startup reads as a bug in sip.
	if err := s.registerRoutes(httpMux); err != nil {
		return err
	}

	if s.certInfo != nil {
		httpMux.HandleFunc("/cert-hash", s.handleCertHash(wtPort))
	}

	wtMux := http.NewServeMux()
	wtMux.HandleFunc("/webtransport", s.handleWebTransport)

	if s.certInfo != nil {
		s.wtServer = &webtransport.Server{
			H3: &http3.Server{
				Addr: wtAddr,
				// webtransport-go listens with this config directly rather
				// than through http3.Server, so it has to offer the h3 ALPN
				// itself. ConfigureTLSConfig clones, so the HTTPS listener
				// that shares certInfo keeps its own protocols.
				TLSConfig:       http3.ConfigureTLSConfig(s.certInfo.TLSConfig),
				Handler:         wtMux,
				EnableDatagrams: true,
			},
			CheckOrigin: s.checkOrigin,
		}
	}

	s.httpServer = &http.Server{
		Addr:         httpAddr,
		Handler:      httpMux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	if s.mainTLSEnabled() {
		s.httpServer.TLSConfig = s.certInfo.TLSConfig
	}

	errChan := make(chan error, 2)

	go func() {
		scheme := "http"
		if s.mainTLSEnabled() {
			scheme = "https"
		}
		logger.Info("HTTP server starting",
			"addr", httpAddr,
			"url", fmt.Sprintf("%s://%s", scheme, urlAddr),
		)
		var err error
		if s.mainTLSEnabled() {
			err = s.httpServer.ListenAndServeTLS(s.config.TLSCert, s.config.TLSKey)
		} else {
			err = s.httpServer.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errChan <- fmt.Errorf("HTTP server error: %w", err)
		}
	}()

	if s.wtServer != nil {
		go func() {
			logger.Info("WebTransport server starting",
				"addr", wtAddr,
				"protocol", "QUIC/UDP",
			)
			// Close cancels the listener's context, so a clean shutdown
			// ends the accept loop with context.Canceled.
			if err := s.wtServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
				logger.Warn("WebTransport server error", "err", err)
			}
		}()
	}

	scheme := "http"
	if s.mainTLSEnabled() {
		scheme = "https"
	}
	logger.Info("server ready",
		"url", fmt.Sprintf("%s://%s", scheme, urlAddr),
	)
	warnStaleEmbed()
	s.warnOverriddenAssets()

	select {
	case <-ctx.Done():
		logger.Info("shutting down web server")

		s.closeAllSessions()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = s.httpServer.Shutdown(shutdownCtx)
		if s.wtServer != nil {
			_ = s.wtServer.Close()
		}
		return nil
	case err := <-errChan:
		return err
	}
}

// tlsRemedy is the second half of every TLS refusal. The refusal itself was
// already correct; what it lacked was a way out that was not "turn the check
// off", so that is the option it names first and the insecure one last.
const tlsRemedy = "set AutoTLS (CLI: --auto-tls) to serve from a self-signed " +
	"certificate sip generates and manages, or pass your own with --cert/--key, " +
	"or set AllowInsecureNoTLS to run in cleartext anyway (insecure)"

// resolveAutoTLS points the TLS paths at sip's managed keypair, generating one
// when there is none, when it has expired, or when it does not cover the
// address being bound.
//
// It runs before validateConfig, so a deployment with AutoTLS set satisfies
// the non-loopback TLS requirement by having TLS rather than by being excused
// from it. Nothing here can relax that check.
func (s *httpServer) resolveAutoTLS() error {
	if !s.config.AutoTLS || s.mainTLSEnabled() {
		return nil
	}
	cert, created, err := EnsureManagedCert(CertOptions{
		Dir:      s.config.CertDir,
		Hosts:    s.config.CertHosts,
		BindHost: s.config.Host,
		Validity: s.config.CertValidity,
	})
	if err != nil {
		return fmt.Errorf("auto TLS: %w", err)
	}
	s.config.TLSCert = cert.CertFile
	s.config.TLSKey = cert.KeyFile

	// The certificate is public by definition and naming it is how a user
	// finds the file to install on a phone. The key's path is left out on
	// purpose: sip's whole job is putting a terminal on a screen someone
	// else may be watching or recording, and a private key's location is
	// not something to volunteer into that.
	if created {
		logger.Info("generated a self-signed TLS certificate",
			"cert", cert.CertFile,
			"expires", cert.NotAfter.Format(time.RFC3339),
			"fingerprint", cert.Fingerprint,
		)
		logger.Warn("browsers do not trust this certificate yet; the first visit shows a warning. Choose Advanced, then Proceed. Run `sip cert info` for the full explanation")
	} else {
		logger.Info("serving TLS from sip's managed certificate",
			"cert", cert.CertFile,
			"expires", cert.NotAfter.Format(time.RFC3339),
		)
	}
	return nil
}

func (s *httpServer) validateConfig() error {
	// Appearance first, and before anything binds a port. Every setting in
	// it fails silently in a browser, so a typo that got through would look
	// like sip ignoring the option rather than like a bad value.
	if err := s.config.Appearance.Validate(); err != nil {
		return err
	}
	if err := s.validateRoutes(); err != nil {
		return err
	}
	if err := s.config.PageAPI.Validate(); err != nil {
		return err
	}
	if err := validateClientTransport(s.config.ClientTransport, s.config.PageAPI); err != nil {
		return err
	}
	for _, a := range s.config.FrameAncestors {
		if a = strings.TrimSpace(a); a == "" || strings.ContainsAny(a, " \t;,\r\n") {
			return fmt.Errorf("FrameAncestors entry %q is not one origin. Give one origin per entry, such as https://app.example.com", a)
		}
	}

	// The TLS rules below, the Host check and the listeners all read the
	// one resolved address. start resolves it under its own context; a
	// caller that validates without starting gets it resolved here.
	if s.bind == bindUnknown {
		if err := s.resolveBind(context.Background()); err != nil {
			return err
		}
	}

	switch {
	case (s.config.TLSCert == "") != (s.config.TLSKey == ""):
		return fmt.Errorf("TLSCert and TLSKey must be provided together")
	case s.hasBasicAuth() && !s.mainTLSEnabled() && !s.config.AllowInsecureNoTLS:
		return fmt.Errorf("basic auth requires TLS; %s", tlsRemedy)
	case !s.mainTLSEnabled() && s.bind != bindLoopback && !s.config.AllowInsecureNoTLS:
		return fmt.Errorf("non-loopback listeners require TLS; %s", tlsRemedy)
	}

	if s.hasBasicAuth() && !s.mainTLSEnabled() && s.config.AllowInsecureNoTLS {
		logger.Warn("basic auth enabled without TLS — credentials are sent in plaintext on every request")
	}
	if !s.mainTLSEnabled() && s.bind != bindLoopback && s.config.AllowInsecureNoTLS {
		logger.Warn("non-loopback bind without TLS — terminal traffic is unencrypted")
	}
	return nil
}

// configureCert loads the configured TLS keypair, or generates a
// self-signed cert for loopback hosts so WebTransport keeps working
// out of the box.
func (s *httpServer) configureCert() error {
	if s.config.TLSCert != "" && s.config.TLSKey != "" {
		cert, err := tls.LoadX509KeyPair(s.config.TLSCert, s.config.TLSKey)
		if err != nil {
			return fmt.Errorf("load TLS keypair: %w", err)
		}
		certInfo, err := newCertInfoFromTLS(cert)
		if err != nil {
			return fmt.Errorf("certinfo from keypair: %w", err)
		}
		s.certInfo = certInfo
		logger.Info("loaded TLS certificate", "cert", s.config.TLSCert)
		return nil
	}

	// Auto-generate self-signed only for loopback. Non-loopback without
	// TLS is already either rejected (validateConfig) or running without
	// WT (no cert) — both fine.
	if s.bind != bindLoopback {
		s.certInfo = nil
		return nil
	}

	logger.Debug("generating self-signed certificate")
	host := s.config.Host
	if host == "" || host == "0.0.0.0" {
		host = "localhost"
	}
	certInfo, err := GenerateSelfSignedCert(host)
	if err != nil {
		logger.Warn("WebTransport disabled: cert generation failed", "err", err)
		s.certInfo = nil
		return nil
	}
	s.certInfo = certInfo
	logger.Info("certificate generated",
		"validity", "10 days",
		"algorithm", "ECDSA P-256",
	)
	return nil
}

func (s *httpServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuth(w, r) {
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	logger.Debug("serving index", "remote", r.RemoteAddr)

	data, ok := s.readAsset("index.html")
	if !ok {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	rendered := s.renderIndex(data)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	s.setFrameHeaders(w.Header())
	_, _ = w.Write(rendered)
}

// setFrameHeaders says which pages may frame the terminal. A page of
// another origin must not: keys typed into the frame reach the shell, and the
// frame's own origin passes the WebSocket origin check. X-Frame-Options
// covers browsers that predate frame-ancestors. It can only say SAMEORIGIN,
// so it is left off when FrameAncestors names other origins.
func (s *httpServer) setFrameHeaders(h http.Header) {
	if s.config.AllowFraming {
		return
	}
	var extra []string
	for _, a := range s.config.FrameAncestors {
		// A source expression cannot hold a space, a semicolon or a comma.
		// Dropping a bad entry keeps it from adding a directive.
		if a = strings.TrimSpace(a); a != "" && !strings.ContainsAny(a, " \t;,\r\n") {
			extra = append(extra, a)
		}
	}
	h.Set("Content-Security-Policy", strings.Join(append([]string{"frame-ancestors 'self'"}, extra...), " "))
	if len(extra) == 0 {
		h.Set("X-Frame-Options", "SAMEORIGIN")
	}
}

// validateClientTransport refuses a ClientTransport that would leave the
// page's origin, and one the page API does not grant.
//
// Both refusals are at startup for the reason PageAPI.Validate gives: the
// client would drop the module and fall back to WebSocket, and that reads
// exactly like sip ignoring the option.
func validateClientTransport(ref string, api PageAPI) error {
	if ref == "" {
		return nil
	}
	if strings.TrimSpace(ref) != ref || strings.ContainsAny(ref, "\\\r\n\t") || strings.HasPrefix(ref, "//") {
		return fmt.Errorf("ClientTransport %q is not a path on this server. Give a path such as static/transport.js", ref)
	}
	u, err := url.Parse(ref)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "" {
		return fmt.Errorf("ClientTransport %q is not a path on this server. Give a path such as static/transport.js", ref)
	}
	if !api.granted(CapTransport) {
		return fmt.Errorf("ClientTransport is set and PageAPI does not grant %q. The module sees every byte of the session, so grant it on purpose: add sip.CapTransport to PageAPI.Grant", string(CapTransport))
	}
	return nil
}

// renderIndex injects per-deployment client config into the index HTML.
// The {{FONT_FACE_EXTRA}} placeholder is replaced with an additional
// @font-face rule + a window.__sipConfig blob carrying the custom family,
// the renderer preference, the touch key bar's key set and the appearance.
func (s *httpServer) renderIndex(data []byte) []byte {
	out := bytes.NewBuffer(make([]byte, 0, len(data)+512))
	body := string(data)

	var extra strings.Builder
	cfg := map[string]any{}
	if s.config.FontPath != "" {
		family := s.config.FontFamily
		if family == "" {
			family = "Sip Custom Font"
		}
		// Serve the font under /static/fonts/custom<ext> via handleStatic's
		// virtual route. Just need a stable URL the browser can hit.
		extra.WriteString(`<style>@font-face { font-family: '`)
		extra.WriteString(family)
		extra.WriteString(`'; src: url('static/fonts/custom`)
		extra.WriteString(filepath.Ext(s.config.FontPath))
		extra.WriteString(`'); font-weight: 100 900; font-style: normal; font-display: block; }</style>`)
		cfg["fontFamily"] = "'" + family + "', 'JetBrainsMono Nerd Font Mono', monospace"
	} else if s.config.FontFamily != "" {
		cfg["fontFamily"] = s.config.FontFamily
	}
	if s.config.Renderer != "" {
		cfg["renderer"] = s.config.Renderer
	}
	if s.config.CtrlVToProgram {
		cfg["ctrlV"] = "program"
	}
	if len(s.config.MobileKeys) > 0 {
		cfg["mobileKeys"] = s.config.MobileKeys
	}
	if len(s.config.MobileRows) > 0 {
		cfg["mobileRows"] = s.config.MobileRows
	}
	if !s.config.MobilePrefix.IsZero() {
		cfg["mobilePrefix"] = s.config.MobilePrefix
	}
	if s.config.DisableMobileKeyBar {
		cfg["mobileKeyBar"] = false
	}
	if mouse := s.config.MobileMouse.clientOptions(); len(mouse) > 0 {
		cfg["mobileMouse"] = mouse
	}
	// The same blob the session handshake sends over MsgOptions, seeded
	// here because the page is built before the handshake: without it the
	// terminal is constructed with the built-in palette and repainted a
	// moment later, which on a light theme is a dark flash on every load.
	if look := s.config.Appearance.clientOptions(); look != nil {
		cfg["appearance"] = look
	}
	// What the page's own script may do through window.sip. It is decided
	// here, once, and never again: the client reads it while terminal.js
	// parses and the handshake does not carry it. A capability that could
	// widen after the deployment's script has already run is a capability
	// whose check is a race, and the wire is the input closest to the
	// program being served.
	if caps := s.config.PageAPI.clientOptions(); caps != nil {
		cfg["pageAPI"] = caps
	}
	// The deployment's transport module, only when it has one, so a page
	// with none stays byte for byte what it was.
	if s.config.ClientTransport != "" {
		cfg["clientTransport"] = s.config.ClientTransport
	}

	// The deployment's own stylesheet and script. They go last in the
	// placeholder, so the stylesheet follows sip's own and an ordinary rule
	// wins on cascade order, and the script is deferred so it runs after
	// terminal.js has published window.sip and before the terminal opens.
	if s.config.ExtraCSS != "" {
		extra.WriteString(`<link rel="stylesheet" href="static/` + extraCSSName + `">`)
	}
	if s.config.ExtraJS != "" {
		extra.WriteString(`<script defer src="static/` + extraJSName + `"></script>`)
	}

	if len(cfg) > 0 {
		blob, _ := json.Marshal(cfg)
		extra.WriteString("<script>window.__sipConfig=")
		extra.Write(blob)
		extra.WriteString(";</script>")
	}

	body = s.injectHead(body, extra.String())
	out.WriteString(body)
	return out.Bytes()
}

// injectHead puts sip's per-deployment markup into the page.
//
// {{FONT_FACE_EXTRA}} is the documented seam and the shipped index.html has
// it. A replaced index.html may not, so the closing </head> tag is the
// fallback, and a page with neither gets a line in the log rather than
// silently dropping every setting the deployment configured.
func (s *httpServer) injectHead(body, markup string) string {
	const placeholder = "{{FONT_FACE_EXTRA}}"
	if strings.Contains(body, placeholder) {
		return strings.ReplaceAll(body, placeholder, markup)
	}
	if markup == "" {
		return body
	}
	if i := strings.Index(body, "</head>"); i >= 0 {
		s.warnIndexSeamOnce("index.html has no {{FONT_FACE_EXTRA}} placeholder. Sip put its settings before </head>")
		return body[:i] + markup + body[i:]
	}
	s.warnIndexSeamOnce("index.html has no {{FONT_FACE_EXTRA}} placeholder and no </head>. Sip served the page without its settings")
	return body
}

// warnIndexSeamOnce keeps a page-assembly complaint to one line per server.
// It is per request otherwise, and a log that repeats every reload is a log
// nobody reads.
func (s *httpServer) warnIndexSeamOnce(msg string) {
	s.indexSeamWarn.Do(func() { logger.Warn(msg) })
}

// contentETag is the ETag of a payload: the first 16 bytes of its SHA-256,
// quoted.
func contentETag(data []byte) string {
	sum := sha256.Sum256(data)
	return etagFromSum(sum[:])
}

func etagFromSum(sum []byte) string {
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// writeRevalidatingHeaders tags a response with an ETag and asks the browser
// to revalidate before reusing it. It reports whether the request was
// answered with 304, in which case the caller must not write a body.
func writeRevalidatingHeaders(w http.ResponseWriter, r *http.Request, etag string) bool {
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

// setStaticContentType names the type of a static file from its extension.
func setStaticContentType(w http.ResponseWriter, path string) {
	switch {
	case strings.HasSuffix(path, ".js"):
		w.Header().Set("Content-Type", "application/javascript")
	case strings.HasSuffix(path, ".css"):
		w.Header().Set("Content-Type", "text/css")
	case strings.HasSuffix(path, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case strings.HasSuffix(path, ".wasm"):
		w.Header().Set("Content-Type", "application/wasm")
	case strings.HasSuffix(path, ".woff2"):
		w.Header().Set("Content-Type", "font/woff2")
	case strings.HasSuffix(path, ".woff"):
		w.Header().Set("Content-Type", "font/woff")
	case strings.HasSuffix(path, ".ttf"):
		w.Header().Set("Content-Type", "font/ttf")
	case strings.HasSuffix(path, ".otf"):
		w.Header().Set("Content-Type", "font/otf")
	// StaticFS lets a deployment add files sip does not ship, so the list
	// covers the types a page asks for that http.DetectContentType cannot
	// name from the bytes alone. PNG, JPEG, GIF and WebP it can, so they
	// are left to it.
	case strings.HasSuffix(path, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	case strings.HasSuffix(path, ".ico"):
		w.Header().Set("Content-Type", "image/x-icon")
	case strings.HasSuffix(path, ".json"):
		w.Header().Set("Content-Type", "application/json")
	case strings.HasSuffix(path, ".webmanifest"):
		w.Header().Set("Content-Type", "application/manifest+json")
	}
}

// handleStatic serves embedded static files plus a virtual
// /static/fonts/custom<ext> route for the user-supplied font.
//
// Assets are served from the binary, so they change whenever sip is rebuilt
// while their URLs stay the same. A long max-age therefore pins a browser to
// a stale client for as long as the header says, and an ES module graph is
// not reliably revalidated by a reload, so the stale copy survives even a
// hard refresh. Every asset is revalidated instead, and an unchanged one
// answers 304.
func (s *httpServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	path, ok := assetName(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// The page is "/". index.html is its template: served as a file, it has
	// no deployment settings, no Content-Security-Policy and no frame
	// headers, so a site could frame it.
	if path == "index.html" {
		http.NotFound(w, r)
		return
	}

	// Virtual custom font route — sniff the prefix instead of an exact
	// match so we accept any extension the user supplied.
	if s.config.FontPath != "" && strings.HasPrefix(path, "fonts/custom") {
		s.serveCustomFont(w, r)
		return
	}

	// ExtraCSS and ExtraJS are config, so they are served from the config
	// rather than from a file. Serving them as files rather than inlining
	// them into the page keeps a deployment's own code out of sip's HTML,
	// which is both an escaping problem and a thing nobody can debug.
	var data []byte
	switch path {
	case extraCSSName:
		if s.config.ExtraCSS == "" {
			http.NotFound(w, r)
			return
		}
		data = []byte(s.config.ExtraCSS)
	case extraJSName:
		if s.config.ExtraJS == "" {
			http.NotFound(w, r)
			return
		}
		data = []byte(s.config.ExtraJS)
	default:
		if data, ok = s.readOverride(path); !ok {
			s.serveEmbedded(w, r, path)
			return
		}
	}

	logger.Debug("serving static", "path", path, "size", len(data))
	setStaticContentType(w, path)
	if writeRevalidatingHeaders(w, r, contentETag(data)) {
		return
	}
	_, _ = w.Write(data)
}

// serveEmbedded serves one of sip's own files straight from the binary. The
// ETag comes from the cache and the body is streamed, so neither a 304 nor a
// 200 copies the file.
func (s *httpServer) serveEmbedded(w http.ResponseWriter, r *http.Request, path string) {
	f, info, etag, ok := embeddedAsset(path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	logger.Debug("serving static", "path", path, "size", info.Size())
	setStaticContentType(w, path)
	if compressible(path) {
		// The body differs by Accept-Encoding, so a cache must key on it.
		w.Header().Add("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			if gz, gzTag, ok := gzippedAsset(path); ok {
				w.Header().Set("Content-Encoding", "gzip")
				if writeRevalidatingHeaders(w, r, gzTag) {
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
				_, _ = w.Write(gz)
				return
			}
		}
	}
	if writeRevalidatingHeaders(w, r, etag) {
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	_, _ = io.Copy(w, f)
}

// customFontState remembers the ETag of the custom font with the size and
// modification time it was computed for. A 304 then costs one stat, and a
// font replaced on disk gets a new tag.
type customFontState struct {
	mu      sync.Mutex
	size    int64
	modTime time.Time
	etag    string
}

func (s *httpServer) serveCustomFont(w http.ResponseWriter, r *http.Request) {
	info, err := os.Stat(s.config.FontPath)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	switch strings.ToLower(filepath.Ext(s.config.FontPath)) {
	case ".woff2":
		w.Header().Set("Content-Type", "font/woff2")
	case ".woff":
		w.Header().Set("Content-Type", "font/woff")
	case ".otf":
		w.Header().Set("Content-Type", "font/otf")
	default:
		w.Header().Set("Content-Type", "font/ttf")
	}

	c := &s.customFont
	c.mu.Lock()
	etag := ""
	if c.etag != "" && c.size == info.Size() && c.modTime.Equal(info.ModTime()) {
		etag = c.etag
	}
	c.mu.Unlock()
	if etag != "" && writeRevalidatingHeaders(w, r, etag) {
		return
	}

	data, err := os.ReadFile(s.config.FontPath)
	if err != nil {
		w.Header().Del("Content-Type")
		http.NotFound(w, nil)
		return
	}
	etag = contentETag(data)
	c.mu.Lock()
	c.size, c.modTime, c.etag = info.Size(), info.ModTime(), etag
	c.mu.Unlock()
	if writeRevalidatingHeaders(w, r, etag) {
		return
	}
	_, _ = w.Write(data)
}

func (s *httpServer) handleCertHash(wtPort string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		hashArray := make([]int, len(s.certInfo.Hash))
		for i, b := range s.certInfo.Hash {
			hashArray[i] = int(b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"algorithm": "sha-256",
			"hashBytes": hashArray,
			"wtUrl":     wtURLFromHost(r.Host, wtPort),
		})
	}
}

func (s *httpServer) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if validateBasicAuth(r, s.config.BasicUsername, s.config.BasicPassword) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="sip"`)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
	return false
}

// authGate wraps a non-session HTTP handler so it fails closed when
// Basic Auth is configured. Static assets stay private.
func (s *httpServer) authGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(w, r) {
			return
		}
		next(w, r)
	}
}

func (s *httpServer) hasBasicAuth() bool {
	return s.config.BasicUsername != "" || s.config.BasicPassword != ""
}

func (s *httpServer) mainTLSEnabled() bool {
	return s.config.TLSCert != "" && s.config.TLSKey != ""
}

// wtURLFromHost builds the WebTransport endpoint the client should dial,
// reusing the hostname the browser reached the HTTP server on and swapping
// in the QUIC/UDP port. Deriving it from the request Host keeps WT working
// under hostname-based and reverse-proxied deployments instead of pinning
// loopback.
func wtURLFromHost(reqHost, wtPort string) string {
	host := reqHost
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		host = h
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("https://%s/webtransport", net.JoinHostPort(host, wtPort))
}
