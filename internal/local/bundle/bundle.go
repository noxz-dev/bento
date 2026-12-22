// Package bundle is what a machine needs to know of a platform to run a part of
// it: the catalog, the limits, and the tested main versions with everything
// Bento reads of them. A Bento server hands it out; without one, local mode
// makes it from a catalog file.
package bundle

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/provider/checkout"
)

type Bundle struct {
	CreatedAt time.Time `json:"created_at"`
	// From is the environment whose versions these are; "" for main.
	From     string        `json:"from,omitempty"`
	Catalog  core.Catalog  `json:"catalog"`
	Baseline core.Baseline `json:"baseline"`
	// Dedicated are the shared services that From runs itself.
	Dedicated []string            `json:"dedicated,omitempty"`
	Snapshots []checkout.Snapshot `json:"snapshots"`
	Images    Images              `json:"images"`
	Registry  Registry            `json:"registry"`
	// Nginx is the image that runs nginx components, with its digest.
	Nginx  string `json:"nginx_image,omitempty"`
	Limits Limits `json:"limits"`
	// Shared is the address of every shared service that has one for developers.
	Shared map[string]string `json:"shared"`
	// TestToken says that the server offers tokens for the test identity.
	TestToken bool `json:"test_token,omitempty"`
}

// Images are digests by image and commit.
type Images map[string]core.Digest

func imageKey(image string, commit core.Commit) string { return image + ":" + string(commit) }

func (i Images) Of(image string, commit core.Commit) core.Digest { return i[imageKey(image, commit)] }
func (i Images) Set(image string, commit core.Commit, d core.Digest) {
	i[imageKey(image, commit)] = d
}

type Registry struct {
	URL      string `json:"url"`
	Insecure bool   `json:"insecure,omitempty"`
}

type Limit struct {
	core.Limit
	PIDs int `json:"pids"`
}

// Limits are the effective ones, per component and for everything else.
type Limits struct {
	Default    Limit            `json:"default"`
	Components map[string]Limit `json:"components"`
}

func limitsOf(cfg *config.Config, names []string) Limits {
	of := func(name string) Limit { return Limit{cfg.Limit(name), cfg.PIDs(name)} }
	l := Limits{Default: of(""), Components: map[string]Limit{}}
	for _, name := range names {
		l.Components[name] = of(name)
	}
	// A dependency has limits of its own only where the config names it.
	for name := range cfg.Limits.Components {
		l.Components[name] = of(name)
	}
	return l
}

// Config is the same as it would be written in a config file.
func (l Limits) Config() config.Limits {
	entry := func(l Limit) config.LimitEntry {
		return config.LimitEntry{Reserve: config.Bytes(l.Reserve), Memory: config.Bytes(l.Memory), CPUs: l.CPUs, PIDs: l.PIDs}
	}
	out := config.Limits{Defaults: entry(l.Default), Components: map[string]config.LimitEntry{}}
	for name, c := range l.Components {
		out.Components[name] = entry(c)
	}
	return out
}

// forOneMachine leaves out of a catalog what only the server may do: tell shared
// services about environments, ask them for tokens, and use shared servers.
func forOneMachine(cat core.Catalog) core.Catalog {
	out := core.Catalog{Components: map[string]core.Descriptor{}, Dependencies: map[string]core.Dependency{}}
	for name, d := range cat.Components {
		if d.Shared != nil {
			s := *d.Shared
			s.EnvHook, s.TestToken = "", ""
			d.Shared = &s
		}
		out.Components[name] = d
	}
	for name, d := range cat.Dependencies {
		d.Server, d.Modes = nil, []core.Mode{core.ModeDedicated}
		out.Dependencies[name] = d
	}
	return out
}

// Addresses is where developers reach the shared services: their url, else the
// host of the public sign-in page.
func Addresses(cat core.Catalog) map[string]string {
	out := map[string]string{}
	for name, d := range cat.Shared() {
		if d.Shared == nil {
			continue
		}
		if d.Shared.URL != "" {
			out[name] = d.Shared.URL
		} else if u, err := url.Parse(d.Shared.SignIn); err == nil && u.Host != "" {
			out[name] = u.Scheme + "://" + u.Host
		}
	}
	return out
}

// Resolver is the part of resolver.Resolver a bundle is made with.
type Resolver interface {
	NewestMain(ctx context.Context) (core.Baseline, error)
	Compose(ctx context.Context, e core.Environment, cause core.Cause) (core.Revision, error)
	Images(ctx context.Context, rev core.Revision) (map[string]core.Digest, []string, error)
}

// Source makes bundles where the Git host and the registry can be read.
type Source struct {
	Store    core.Store
	Provider core.Provider
	Registry core.Registry
	Resolver Resolver
	Central  func() core.Catalog
	Config   func() *config.Config
	// TestLogin asks a shared service for a token; nil offers none.
	TestLogin func(ctx context.Context, service core.Descriptor, env string) (*core.Login, error)
}

// Bundle returns the versions of main, or those that the environment from runs.
func (s *Source) Bundle(ctx context.Context, from string) (Bundle, error) {
	cat, cfg := s.Central(), s.Config()
	rev, err := s.revision(ctx, from)
	if err != nil {
		return Bundle{}, err
	}
	digests, _, err := s.Resolver.Images(ctx, rev)
	if err != nil {
		return Bundle{}, err
	}
	b := Bundle{
		CreatedAt: time.Now().UTC(), From: from, Catalog: forOneMachine(cat),
		Baseline: core.Baseline{Ref: cmp.Or(from, rev.Baseline.Ref), PinnedAt: rev.Baseline.PinnedAt, Commits: map[string]core.Commit{}},
		Images:   Images{}, Registry: Registry{URL: cfg.Registry.URL, Insecure: cfg.Registry.Insecure},
		Limits: limitsOf(cfg, slices.Collect(maps.Keys(rev.Components))), Shared: Addresses(cat), TestToken: s.tokenService().Component != "",
	}
	taken := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(rev.Components)) {
		pin, d := rev.Components[name], rev.Descriptors[name]
		b.Baseline.Commits[name] = pin.Commit
		if d.Scope == core.ScopeShared {
			b.Dedicated = append(b.Dedicated, name)
		}
		if d.Image != "" && digests[name] != "" {
			b.Images.Set(d.Image, pin.Commit, digests[name])
		}
		key := string(d.Repository) + "@" + string(pin.Commit)
		if taken[key] {
			continue
		}
		taken[key] = true
		snap, err := s.snapshot(ctx, cat, d.Repository, pin.Commit, cmp.Or(rev.Baseline.Commits[name], pin.Commit))
		if err != nil {
			return Bundle{}, err
		}
		b.Snapshots = append(b.Snapshots, snap)
	}
	if b.Nginx, err = Pin(ctx, s.Registry, cfg.Nginx); err != nil {
		return Bundle{}, err
	}
	return b, nil
}

func (s *Source) revision(ctx context.Context, from string) (core.Revision, error) {
	if from == "" {
		base, ok, err := s.Store.VerifiedBaseline(ctx)
		if err == nil && (!ok || len(base.Commits) == 0) {
			base, err = s.Resolver.NewestMain(ctx)
		}
		if err != nil {
			return core.Revision{}, err
		}
		return s.Resolver.Compose(ctx, core.Environment{Layers: core.Layers{Baseline: base}}, core.Cause{Intent: "local"})
	}
	e, err := s.Store.EnvironmentByName(ctx, from)
	if err != nil {
		return core.Revision{}, err
	}
	// The newest revision may still wait for its images. The applied one has run.
	return s.Store.Revision(ctx, e.ID, cmp.Or(e.Applied.Revision, e.Revision))
}

// snapshot reads a repository once per commit.
func (s *Source) snapshot(ctx context.Context, cat core.Catalog, repo core.RepoName, at, main core.Commit) (checkout.Snapshot, error) {
	var snap checkout.Snapshot
	var known []byte
	for _, name := range slices.Sorted(slices.Values(cat.Repositories()[repo])) {
		raw, err := json.Marshal(cat.Components[name])
		if err != nil {
			return snap, err
		}
		known = append(known, raw...)
	}
	sum := sha256.Sum256(known)
	key := fmt.Sprintf("local:1:%s:%s", main, hex.EncodeToString(sum[:8]))
	if raw, ok, err := s.Store.GitCache(ctx, repo, at, key); err != nil {
		return snap, err
	} else if ok && json.Unmarshal(raw, &snap) == nil {
		return snap, nil
	}
	snap, _, err := checkout.Take(ctx, s.Provider, cat, repo, at, main)
	if err != nil {
		return snap, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return snap, err
	}
	return snap, s.Store.SaveGitCache(ctx, repo, at, key, raw)
}

// Pin gives an image reference its digest. "" means that the registry has none.
func Pin(ctx context.Context, reg core.Registry, ref string) (string, error) {
	if ref == "" || strings.Contains(ref, "@") {
		return ref, nil
	}
	image, tag := ref, "latest"
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		image, tag = ref[:i], ref[i+1:]
	}
	d, found, err := reg.Resolve(ctx, image, tag)
	if err != nil || !found {
		return "", err
	}
	return image + "@" + string(d), nil
}

// tokenService is the shared service that hands out tokens for tests.
func (s *Source) tokenService() core.Descriptor {
	shared := s.Central().Shared()
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		if d := shared[name]; d.Shared != nil && d.Shared.TestToken != "" && s.TestLogin != nil {
			d.Component = name
			return d
		}
	}
	return core.Descriptor{}
}

// localMode stands for the name of the environment, which the server does not
// know. No environment can be called that, so none can fetch such a token itself.
const localMode = "~local"

// TestToken returns a token for the test identity.
func (s *Source) TestToken(ctx context.Context) (core.Login, error) {
	d := s.tokenService()
	if d.Component == "" {
		return core.Login{}, core.Errorf(core.ReasonNotFound, "no shared service of the platform offers a test token")
	}
	l, err := s.TestLogin(ctx, d, localMode)
	if err != nil {
		return core.Login{}, err
	}
	return *l, nil
}
