// Package reference parses image references such as "alpine",
// "ghcr.io/org/app:1.2" or "localhost:5000/probe@sha256:...", normalising
// them the way Docker does (docker.io domain, library/ prefix, latest tag).
package reference

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/mananbatraa/mini-container-runtime/internal/digest"
)

// DefaultDomain is used when a reference names no registry.
const DefaultDomain = "docker.io"

// DefaultTag is used when a reference names neither tag nor digest.
const DefaultTag = "latest"

var (
	componentRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	tagRe       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	domainRe    = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*(?::[0-9]+)?$`)
)

// Reference is a fully qualified image reference.
type Reference struct {
	Domain     string        // registry host[:port], e.g. "docker.io"
	Repository string        // path, e.g. "library/alpine"
	Tag        string        // e.g. "3.20"; empty when only a digest was given
	Digest     digest.Digest // optional pinned manifest digest
}

// Parse parses and normalises s.
func Parse(s string) (Reference, error) {
	if s == "" {
		return Reference{}, fmt.Errorf("invalid reference: empty")
	}
	if len(s) > 255 {
		return Reference{}, fmt.Errorf("invalid reference: longer than 255 characters")
	}
	var ref Reference
	name := s
	if at := strings.IndexByte(name, '@'); at >= 0 {
		d, err := digest.Parse(name[at+1:])
		if err != nil {
			return Reference{}, fmt.Errorf("invalid reference %q: %w", s, err)
		}
		ref.Digest = d
		name = name[:at]
	}
	// A tag follows the last ':' that comes after the last '/'.
	if colon := strings.LastIndexByte(name, ':'); colon > strings.LastIndexByte(name, '/') {
		tag := name[colon+1:]
		if !tagRe.MatchString(tag) {
			return Reference{}, fmt.Errorf("invalid reference %q: bad tag %q", s, tag)
		}
		ref.Tag = tag
		name = name[:colon]
	}

	first, rest, hasSlash := strings.Cut(name, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		if !domainRe.MatchString(first) {
			return Reference{}, fmt.Errorf("invalid reference %q: bad registry %q", s, first)
		}
		ref.Domain = first
		ref.Repository = rest
	} else {
		ref.Domain = DefaultDomain
		ref.Repository = name
	}
	if ref.Domain == "index.docker.io" {
		ref.Domain = DefaultDomain
	}
	if ref.Domain == DefaultDomain && !strings.Contains(ref.Repository, "/") {
		ref.Repository = "library/" + ref.Repository
	}
	if ref.Repository == "" {
		return Reference{}, fmt.Errorf("invalid reference %q: empty repository", s)
	}
	for _, c := range strings.Split(ref.Repository, "/") {
		if !componentRe.MatchString(c) {
			return Reference{}, fmt.Errorf("invalid reference %q: bad path component %q (must be lowercase alphanumerics and separators)", s, c)
		}
	}
	if ref.Tag == "" && ref.Digest == "" {
		ref.Tag = DefaultTag
	}
	return ref, nil
}

// Name returns domain/repository.
func (r Reference) Name() string { return r.Domain + "/" + r.Repository }

// Identifier is what to ask the registry for: the digest if pinned, else the tag.
func (r Reference) Identifier() string {
	if r.Digest != "" {
		return string(r.Digest)
	}
	return r.Tag
}

// String returns the canonical form, e.g. "docker.io/library/alpine:3.20".
func (r Reference) String() string {
	s := r.Name()
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + string(r.Digest)
	}
	return s
}

// Familiar returns the short form Docker users expect, e.g. "alpine:3.20".
func (r Reference) Familiar() string {
	name := r.Name()
	if r.Domain == DefaultDomain {
		name = strings.TrimPrefix(r.Repository, "library/")
	}
	if r.Tag != "" {
		name += ":" + r.Tag
	}
	if r.Digest != "" {
		name += "@" + string(r.Digest)
	}
	return name
}
