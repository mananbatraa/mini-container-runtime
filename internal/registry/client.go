// Package registry is a small, dependency-free client for the OCI
// distribution API: anonymous bearer-token auth, manifest and index
// resolution for the host platform, and digest-verified blob downloads.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/reference"
)

// maxManifestSize bounds manifest and config downloads held in memory.
const maxManifestSize = 4 << 20

var manifestAccept = strings.Join([]string{
	oci.MediaTypeImageIndex,
	oci.MediaTypeImageManifest,
	oci.MediaTypeDockerManifestList,
	oci.MediaTypeDockerManifest,
}, ", ")

// ErrNotFound is returned when the registry answers 404.
var ErrNotFound = errors.New("not found")

// Options configures a Client.
type Options struct {
	// HTTPClient defaults to a client with sane timeouts.
	HTTPClient *http.Client
	// Insecure lists registry hosts reached over plain HTTP. Loopback hosts
	// (localhost, 127.0.0.0/8, ::1) are always plain HTTP, as with Docker.
	Insecure []string
	// DockerHubMirror, when set (e.g. "mirror.gcr.io"), serves docker.io pulls.
	DockerHubMirror string
	// UserAgent sent with every request.
	UserAgent string
	// Retries for transient failures (network errors, 429, 5xx). Default 3.
	Retries int
	// Backoff before the first retry; doubles each time. Default 500ms.
	Backoff time.Duration
}

// Client talks to OCI registries. It is safe for concurrent use.
type Client struct {
	opts   Options
	http   *http.Client
	mu     sync.Mutex
	tokens map[string]string // "host|repo" -> bearer token
}

// New returns a Client.
func New(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConnsPerHost:   8,
		}}
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "mcr/0.1 (+https://github.com/mananbatraa/mini-container-runtime)"
	}
	if opts.Retries == 0 {
		opts.Retries = 3
	}
	if opts.Backoff == 0 {
		opts.Backoff = 500 * time.Millisecond
	}
	return &Client{opts: opts, http: hc, tokens: map[string]string{}}
}

// Host returns the registry host that serves ref's domain.
func (c *Client) Host(ref reference.Reference) string {
	if ref.Domain == reference.DefaultDomain {
		if c.opts.DockerHubMirror != "" {
			return c.opts.DockerHubMirror
		}
		return "registry-1.docker.io"
	}
	return ref.Domain
}

func (c *Client) scheme(host string) string {
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	if hostname == "localhost" {
		return "http"
	}
	if ip := net.ParseIP(hostname); ip != nil && ip.IsLoopback() {
		return "http"
	}
	for _, h := range c.opts.Insecure {
		if h == host || h == hostname {
			return "http"
		}
	}
	return "https"
}

func (c *Client) url(ref reference.Reference, kind, id string) string {
	host := c.Host(ref)
	return fmt.Sprintf("%s://%s/v2/%s/%s/%s", c.scheme(host), host, ref.Repository, kind, id)
}

// Resolved is the result of resolving a reference to a single-platform image.
type Resolved struct {
	ManifestDigest digest.Digest
	Manifest       oci.Manifest
	ManifestBytes  []byte
	// IndexDigest is set when the reference pointed at a multi-platform index.
	IndexDigest digest.Digest
}

// Resolve fetches ref's manifest, following an index to the entry for
// platform.
func (c *Client) Resolve(ctx context.Context, ref reference.Reference, platform oci.Platform) (*Resolved, error) {
	body, mt, dgst, err := c.fetchManifest(ctx, ref, ref.Identifier())
	if err != nil {
		return nil, err
	}
	res := &Resolved{}
	if oci.IsIndex(mt) {
		var idx oci.Index
		if err := json.Unmarshal(body, &idx); err != nil {
			return nil, fmt.Errorf("decode index %s: %w", ref, err)
		}
		desc, err := SelectPlatform(idx, platform)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		res.IndexDigest = dgst
		body, mt, dgst, err = c.fetchManifest(ctx, ref, string(desc.Digest))
		if err != nil {
			return nil, err
		}
		if dgst != desc.Digest {
			return nil, fmt.Errorf("%w: index entry %s served as %s", digest.ErrMismatch, desc.Digest, dgst)
		}
	}
	if !oci.IsManifest(mt) {
		return nil, fmt.Errorf("%s: unsupported manifest media type %q", ref, mt)
	}
	var m oci.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("decode manifest %s: %w", ref, err)
	}
	if m.SchemaVersion != 2 {
		return nil, fmt.Errorf("%s: unsupported manifest schemaVersion %d", ref, m.SchemaVersion)
	}
	if err := m.Config.Digest.Validate(); err != nil {
		return nil, fmt.Errorf("%s: config: %w", ref, err)
	}
	for i, l := range m.Layers {
		if err := l.Digest.Validate(); err != nil {
			return nil, fmt.Errorf("%s: layer %d: %w", ref, i, err)
		}
	}
	res.ManifestDigest, res.Manifest, res.ManifestBytes = dgst, m, body
	return res, nil
}

// SelectPlatform picks the index entry for platform, preferring an exact
// variant match.
func SelectPlatform(idx oci.Index, platform oci.Platform) (oci.Descriptor, error) {
	var fallback *oci.Descriptor
	var seen []string
	for i := range idx.Manifests {
		d := idx.Manifests[i]
		if d.Platform == nil || !oci.IsManifest(d.MediaType) && d.MediaType != "" {
			continue
		}
		seen = append(seen, d.Platform.String())
		if !platform.Matches(*d.Platform) {
			continue
		}
		if d.Platform.Variant == platform.Variant {
			return d, nil
		}
		if fallback == nil {
			fallback = &idx.Manifests[i]
		}
	}
	if fallback != nil {
		return *fallback, nil
	}
	return oci.Descriptor{}, fmt.Errorf("no manifest for platform %s (available: %s)", platform, strings.Join(seen, ", "))
}

func (c *Client) fetchManifest(ctx context.Context, ref reference.Reference, id string) ([]byte, string, digest.Digest, error) {
	resp, err := c.do(ctx, ref, http.MethodGet, c.url(ref, "manifests", id), manifestAccept)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("read manifest %s: %w", ref, err)
	}
	if len(body) > maxManifestSize {
		return nil, "", "", fmt.Errorf("manifest %s larger than %d bytes", ref, maxManifestSize)
	}
	got := digest.FromBytes(body)
	if strings.HasPrefix(id, digest.Algorithm+":") && got != digest.Digest(id) {
		return nil, "", "", fmt.Errorf("%w: manifest %s hashed to %s", digest.ErrMismatch, id, got)
	}
	if hdr := resp.Header.Get("Docker-Content-Digest"); hdr != "" && hdr != string(got) {
		return nil, "", "", fmt.Errorf("%w: registry says %s, content is %s", digest.ErrMismatch, hdr, got)
	}
	mt := resp.Header.Get("Content-Type")
	if mt, _, _ = strings.Cut(mt, ";"); !oci.IsIndex(mt) && !oci.IsManifest(mt) {
		// Some registries send application/json; trust the body's mediaType.
		var probe struct {
			MediaType string            `json:"mediaType"`
			Manifests []json.RawMessage `json:"manifests"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return nil, "", "", fmt.Errorf("decode manifest %s: %w", ref, err)
		}
		switch {
		case probe.MediaType != "":
			mt = probe.MediaType
		case probe.Manifests != nil:
			mt = oci.MediaTypeImageIndex
		default:
			mt = oci.MediaTypeImageManifest
		}
	}
	return body, mt, got, nil
}

// FetchBlob streams the blob desc into w, verifying digest and size. On a
// verification error w has received bad bytes; callers write to a temp file.
func (c *Client) FetchBlob(ctx context.Context, ref reference.Reference, desc oci.Descriptor, w io.Writer) error {
	if err := desc.Digest.Validate(); err != nil {
		return err
	}
	resp, err := c.do(ctx, ref, http.MethodGet, c.url(ref, "blobs", string(desc.Digest)), "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	v := digest.NewVerifier(desc.Digest)
	limit := desc.Size
	if limit <= 0 {
		limit = 1 << 40
	}
	if _, err := io.Copy(io.MultiWriter(w, v), io.LimitReader(resp.Body, limit+1)); err != nil {
		return fmt.Errorf("download %s: %w", desc.Digest, err)
	}
	size := desc.Size
	if size <= 0 {
		size = -1
	}
	return v.Verify(size)
}

// FetchConfig downloads and decodes an image config blob.
func (c *Client) FetchConfig(ctx context.Context, ref reference.Reference, desc oci.Descriptor) (*oci.ImageConfig, []byte, error) {
	if desc.Size > maxManifestSize {
		return nil, nil, fmt.Errorf("config %s too large (%d bytes)", desc.Digest, desc.Size)
	}
	var buf bytes.Buffer
	if err := c.FetchBlob(ctx, ref, desc, &buf); err != nil {
		return nil, nil, err
	}
	var cfg oci.ImageConfig
	if err := json.Unmarshal(buf.Bytes(), &cfg); err != nil {
		return nil, nil, fmt.Errorf("decode config %s: %w", desc.Digest, err)
	}
	return &cfg, buf.Bytes(), nil
}

// do performs a request with auth and retries; non-2xx responses become errors.
func (c *Client) do(ctx context.Context, ref reference.Reference, method, rawURL, accept string) (*http.Response, error) {
	key := c.Host(ref) + "|" + ref.Repository
	backoff := c.opts.Backoff
	var lastErr error
	for attempt := 0; attempt <= c.opts.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		resp, err := c.send(ctx, method, rawURL, accept, c.token(key))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			challenge := resp.Header.Get("WWW-Authenticate")
			drain(resp)
			tok, err := c.authenticate(ctx, challenge, ref)
			if err != nil {
				return nil, err
			}
			c.setToken(key, tok)
			resp, err = c.send(ctx, method, rawURL, accept, tok)
			if err != nil {
				lastErr = err
				continue
			}
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp, nil
		case resp.StatusCode == http.StatusNotFound:
			drain(resp)
			return nil, fmt.Errorf("%s %s: %w", method, redact(rawURL), ErrNotFound)
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("%s %s: %s", method, redact(rawURL), resp.Status)
			drain(resp)
			continue
		default:
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%s %s: %s: %s", method, redact(rawURL), resp.Status, strings.TrimSpace(string(msg)))
		}
	}
	return nil, fmt.Errorf("after %d attempts: %w", c.opts.Retries+1, lastErr)
}

func (c *Client) send(ctx context.Context, method, rawURL, accept, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return c.http.Do(req)
}

// authenticate obtains an anonymous pull token as the challenge describes.
func (c *Client) authenticate(ctx context.Context, header string, ref reference.Reference) (string, error) {
	ch, err := ParseChallenge(header)
	if err != nil {
		return "", fmt.Errorf("registry auth: %w", err)
	}
	if ch.Scheme != "bearer" {
		return "", fmt.Errorf("registry auth: unsupported scheme %q (only anonymous bearer tokens are supported)", ch.Scheme)
	}
	realm := ch.Params["realm"]
	u, err := url.Parse(realm)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("registry auth: bad realm %q", realm)
	}
	q := u.Query()
	if s := ch.Params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := ch.Params["scope"]
	if scope == "" {
		scope = "repository:" + ref.Repository + ":pull"
	}
	q.Set("scope", scope)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", c.opts.UserAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("registry auth: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry auth: token endpoint returned %s", resp.Status)
	}
	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("registry auth: decode token: %w", err)
	}
	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return "", fmt.Errorf("registry auth: token endpoint returned no token")
	}
	return tok, nil
}

func (c *Client) token(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[key]
}

func (c *Client) setToken(key, tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[key] = tok
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// redact drops the query string, which can carry signed CDN credentials.
func redact(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		return raw[:i]
	}
	return raw
}
