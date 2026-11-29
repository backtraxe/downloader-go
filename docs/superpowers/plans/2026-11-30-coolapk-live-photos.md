# CoolAPK Live Photos Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans or superpowers:subagent-driven-development. Steps use checkbox (`- [ ]`) tracking.

**Goal:** Download both original still images and the signed MP4 streams for CoolAPK live-photo feeds.

**Architecture:** Reuse the generic page scraper for images, tiles, and result accounting, but add a small CoolAPK-specificbackend that resolves live-photo videos through the app API and injects the resulting `.mp4` URLs into the generic candidate list. Routing and site naming move from the unknown-host fallback to an explicit `coolapk.com` site entry.

**Tech Stack:** Go 1.27, `encoding/base64`, `crypto/md5`, `crypto/sha256`, `net/url`, `net/http`, `golang.org/x/crypto/blowfish`, `internal/httpclient`.

**Spec:** none.

## Global Constraints

- All Go commands use `CGO_ENABLED=0`.
- No new third-party dependencies.
- Live-photo video resolution is an App-API feature; it must not regress the generic web scraper.
- Bcrypt implementation uses a custom salt and a copy of the xCrypto BSD algorithm; attribution note is required.
- Tests must be offline and use `httptest.Server`.

## Review Focus

- Feed without a numeric ID: backend must still download original images, and must not panic on live-photo resolution.
- Feed with multiple `message-image` elements: `.m.jpg` must be stripped before calling `showVideo`.
- Live-photo images without an app 302 response: no video candidate is added and no failure leaks to the main download.
- CoolAPK URLs that produce 404 from `showVideo`: video resolution is skipped.
- Non-CoolAPK sites: generic resolver must not be triggered.

---

### Task 1: Add CoolAPK site and backend package

**Files**
- Modify `internal/sites/sites.go`
- Create `internal/backend/coolapk/backend.go`
- Test `internal/backend/coolapk/backend_test.go`

**Interfaces**
- New site key: `coolapk.com`
- New downloader signature: `func Download(ctx context.Context, rawURL string, force bool) result.Result`

**Steps**
- Add `coolapk.com` to `siteHosts`.
- Implement in-memory token + device generation.
- Write a failing test asserting `sites.Detect("https://www.coolapk.com/feed/75337396") == "coolapk.com"`.
- Implement the site mapping and verify the test.

---

### Task 2: Add generic candidate resolver

**Files**
- Modify `internal/backend/generic/generic.go`
- Modify `internal/backend/generic/generic_test.go`

**Interfaces**
- New exported type: `CandidateResolver func(ctx context.Context, doc *goquery.Document, rawURL string) []Candidate`
- New field on `generic.Downloader`: `Resolve CandidateResolver`

**Steps**
- Make the downloader call `Resolve` after `ExtractCandidates` and before the decorative filter.
- Add a test that receives one HTML image plus one resolver-injected `.mp4` candidate.
- Verify that both image and video land in `Post.Files`.

---

### Task 3: Resolve CoolAPK live photos

**Files**
- Create `internal/backend/coolapk/resolver.go`
- Create `internal/backend/coolapk/token.go`
- Test `internal/backend/coolapk/resolver_test.go`

**Interfaces**
- `LivePhoto(ctx context.Context, http *httpclient.Client, doc *goquery.Document, rawURL string) []generic.Candidate`
- `Token(now time.Time, device string) string`

**Steps**
- Generate a random `device` string.
- Build the token as `md5(base64(token://com.coolapk.market/...)) + device + 0x<hex now>`.
- Parse `.message-image` URLs.
- Take only URLs containing `livepic`.
- Call `https://api.coolapk.com/v6/livePhoto/showVideo?picUrl=<encoded cover>`.
- Treat a successful response as a resolved `.mp4` candidate.
- Write a test with an `httptest.Server` returning `302` and check that one `.mp4` candidate is returned.

---

### Task 4: Wire the backend into routing and the CLI

**Files**
- Modify `internal/dispatch/dispatch.go`
- Modify `cmd/downloader/main.go`
- Modify `README.md`

**Interfaces**
- New handler in `dispatch.Handlers`: `Coolapk`
- New dispatch case for `coolapk.com`
- New main constructor: `coolapk.Downloader`

**Steps**
- Add a `Coolapk` handler to `dispatch.Handlers`.
- Route `coolapk.com` to it before the generic fallback.
- Construct the backend in `main.go` with the Chrome120 generic client.
- Update README with a short note that CoolAPK pages download both stills and live-photo videos when available.
- Add a dispatch test against the new handler.
