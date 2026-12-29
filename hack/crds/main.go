/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command crds downloads the CRDs of the operators Sartor has presets for, at
// the versions and checksums of sources.json. See README.md.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	sourcesFile = "hack/crds/sources.json"
	maxFileSize = 32 << 20
	maxAttempts = 4
)

// source is a release of an operator.
type source struct {
	// Preset is the name of the preset the CRDs are for.
	Preset string `json:"preset"`
	// Repository is a GitHub repository, Ref a tag in it.
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	License    string `json:"license"`
	// Fixed keeps an old release that is tested besides the newest one.
	Fixed bool   `json:"fixed,omitempty"`
	Files []file `json:"files"`
}

type file struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

func main() {
	update := flag.Bool("update", false, "Change sources.json to the newest releases first.")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: go run ./hack/crds [-update] <directory>")
		os.Exit(2)
	}
	d := &downloader{
		client:  &http.Client{Timeout: time.Minute},
		github:  "https://github.com",
		raw:     "https://raw.githubusercontent.com",
		backoff: time.Second,
	}
	if err := d.run(context.Background(), sourcesFile, flag.Arg(0), *update); err != nil {
		fmt.Fprintln(os.Stderr, "crds:", err)
		os.Exit(1)
	}
}

type downloader struct {
	client *http.Client
	// github and raw are the addresses of GitHub and of its file contents.
	github, raw string
	backoff     time.Duration
}

func (d *downloader) run(ctx context.Context, sources, dir string, update bool) error {
	data, err := os.ReadFile(sources)
	if err != nil {
		return err
	}
	var list []source
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("%s: %w", sources, err)
	}
	var errs []error
	for i := range list {
		if err := d.download(ctx, &list[i], dir, update); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", list[i].Preset, err))
		}
	}
	if err := errors.Join(errs...); err != nil || !update {
		return err
	}
	out, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(sources, append(out, '\n'), 0o600)
}

// download stores the files of the source that are not in dir yet. With update,
// it moves the source to the newest release unless it is fixed, and records
// the checksums that are new.
func (d *downloader) download(ctx context.Context, s *source, dir string, update bool) error {
	moved := false
	if update && !s.Fixed {
		ref, err := d.latest(ctx, s.Repository)
		if err != nil {
			return err
		}
		if ref != s.Ref {
			fmt.Printf("%s: %s -> %s\n", s.Preset, s.Ref, ref)
			s.Ref, moved = ref, true
		}
	}
	for i := range s.Files {
		f := &s.Files[i]
		target := filepath.Join(dir, s.Preset+"-"+s.Ref, path.Base(f.Path))
		if have, err := os.ReadFile(target); err == nil && checksum(have) == f.SHA256 {
			continue
		}
		body, err := d.get(ctx, fmt.Sprintf("%s/%s/%s/%s", d.raw, s.Repository, s.Ref, f.Path))
		if err != nil {
			return err
		}
		if moved || update && f.SHA256 == "" {
			f.SHA256 = checksum(body)
		} else if got := checksum(body); got != f.SHA256 {
			return fmt.Errorf("%s at %s has the checksum %s, want %s", f.Path, s.Ref, got, f.SHA256)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(target, body, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// latest returns the tag of the newest release. GitHub redirects to it, which
// needs no token, unlike its API.
func (d *downloader) latest(ctx context.Context, repository string) (string, error) {
	client := *d.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, d.github+"/"+repository+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	_, tag, ok := strings.Cut(resp.Header.Get("Location"), "/releases/tag/")
	if !ok || tag == "" {
		return "", fmt.Errorf("%s has no newest release: %s", repository, resp.Status)
	}
	return tag, nil
}

func (d *downloader) get(ctx context.Context, url string) ([]byte, error) {
	var last error
	for attempt := range maxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d.backoff << attempt):
			}
		}
		body, retry, err := d.try(ctx, url)
		if err == nil || !retry {
			return body, err
		}
		last = err
	}
	return nil, last
}

func (d *downloader) try(ctx context.Context, url string) (body []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
		return nil, retry, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(resp.Body, maxFileSize+1))
	if err != nil {
		return nil, true, err
	}
	if n > maxFileSize {
		return nil, false, fmt.Errorf("GET %s: larger than %d bytes", url, maxFileSize)
	}
	return buf.Bytes(), false, nil
}
