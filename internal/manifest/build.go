package manifest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/caedis/gtnh-daily-updater/internal/logging"
)

// DailyBuildsRepo publishes every daily build as a release whose tag looks like
// "daily-2026-10-27+803" and carries the build manifest as a zipped asset.
// It only keeps the most recent builds.
const DailyBuildsRepo = "GTNewHorizons/GTNH-Daily-Builds"

// BuildCacheDir is the folder, inside the instance directory, where fetched
// build manifests are kept, so a pinned build keeps working after its release
// is pruned from GTNH-Daily-Builds.
const BuildCacheDir = ".gtnh-build-manifests"

// These are vars so tests can point them at a local server.
var (
	dailyBuildsReleaseURL = "https://api.github.com/repos/" + DailyBuildsRepo + "/releases/tags/"
	// DreamAssemblerXXL commits the manifest of every daily build to
	// releases/manifests/daily.json together with its changelog.
	dailyHistoryCommitsURL = "https://api.github.com/repos/GTNewHorizons/DreamAssemblerXXL/commits"
	dailyHistoryRawURL     = "https://raw.githubusercontent.com/GTNewHorizons/DreamAssemblerXXL/"
)

const (
	buildManifestSuffix = "-manifest.json.zip"
	dailyManifestPath   = "releases/manifests/daily.json"
)

// errNotFound marks an HTTP 404, e.g. a build release that was pruned.
var errNotFound = errors.New("not found")

// dailyChangelogCommit matches the DreamAssemblerXXL commit that records a
// daily build, e.g. "Upload daily changelog from daily 888 to 891".
var dailyChangelogCommit = regexp.MustCompile(`^Upload daily changelog from daily \d+ to (\d+)\s*$`)

// BuildNumber returns the build counter from a GTNH-Daily-Builds tag,
// e.g. 803 for "daily-2026-10-27+803".
func BuildNumber(tag string) (int, error) {
	i := strings.LastIndex(tag, "+")
	if i < 0 {
		return 0, fmt.Errorf("build tag %q has no +<number> suffix", tag)
	}
	n, err := strconv.Atoi(tag[i+1:])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("build tag %q has no valid build number", tag)
	}
	return n, nil
}

// FetchBuild returns the manifest of a specific daily build. It is read from
// cacheDir when it was fetched before, otherwise from the GTNH-Daily-Builds
// release, or, when that release was pruned, from the DreamAssemblerXXL history.
// A fetched manifest is saved to cacheDir; pass "" to disable the cache.
func FetchBuild(ctx context.Context, tag, token, cacheDir string) (*DailyManifest, error) {
	tag = strings.TrimSpace(tag)
	number, err := BuildNumber(tag)
	if err != nil {
		return nil, err
	}

	if m, ok := loadCachedBuild(cacheDir, tag); ok {
		logging.Infof("Using the cached manifest of daily build %s\n", tag)
		return m, nil
	}

	m, err := fetchBuildRelease(ctx, tag, token)
	if errors.Is(err, errNotFound) {
		logging.Infof("Daily build %s is no longer on %s, reading its manifest from the DreamAssemblerXXL history\n", tag, DailyBuildsRepo)
		var historyErr error
		m, historyErr = fetchBuildFromHistory(ctx, tag, number, token)
		if historyErr != nil {
			return nil, fmt.Errorf("%w; DreamAssemblerXXL history: %v", err, historyErr)
		}
	} else if err != nil {
		return nil, err
	}

	// A failed write only costs a download next time, so it does not fail the update.
	_ = saveCachedBuild(cacheDir, tag, m)
	return m, nil
}

func cachedBuildPath(cacheDir, tag string) string {
	return filepath.Join(cacheDir, tag+".json")
}

func loadCachedBuild(cacheDir, tag string) (*DailyManifest, bool) {
	if cacheDir == "" {
		return nil, false
	}
	data, err := os.ReadFile(cachedBuildPath(cacheDir, tag))
	if err != nil {
		return nil, false
	}
	var m DailyManifest
	if err := json.Unmarshal(data, &m); err != nil || m.Config == "" {
		return nil, false
	}
	return &m, true
}

func saveCachedBuild(cacheDir, tag string, m *DailyManifest) error {
	if cacheDir == "" {
		return nil
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	tmp := cachedBuildPath(cacheDir, tag) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, cachedBuildPath(cacheDir, tag))
}

// fetchBuildFromHistory finds the DreamAssemblerXXL commit that recorded build
// number (searching around the date in the tag) and reads daily.json from it.
func fetchBuildFromHistory(ctx context.Context, tag string, number int, token string) (*DailyManifest, error) {
	// Tags look like "daily-2026-10-27+803".
	datePart := strings.TrimPrefix(tag[:strings.LastIndex(tag, "+")], "daily-")
	day, err := time.Parse("2006-01-02", datePart)
	if err != nil {
		return nil, fmt.Errorf("build tag %q has no date to search the history by", tag)
	}

	q := url.Values{}
	q.Set("path", dailyManifestPath)
	q.Set("since", day.AddDate(0, 0, -2).Format(time.RFC3339))
	q.Set("until", day.AddDate(0, 0, 3).Format(time.RFC3339))
	q.Set("per_page", "100")
	data, err := get(ctx, dailyHistoryCommitsURL+"?"+q.Encode(), token)
	if err != nil {
		return nil, fmt.Errorf("listing commits: %w", err)
	}
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(data, &commits); err != nil {
		return nil, fmt.Errorf("parsing commits: %w", err)
	}

	for _, c := range commits {
		title, _, _ := strings.Cut(c.Commit.Message, "\n")
		match := dailyChangelogCommit.FindStringSubmatch(title)
		if match == nil || match[1] != strconv.Itoa(number) {
			continue
		}
		raw, err := get(ctx, dailyHistoryRawURL+c.SHA+"/"+dailyManifestPath, "")
		if err != nil {
			return nil, fmt.Errorf("downloading %s at %s: %w", dailyManifestPath, c.SHA, err)
		}
		var m DailyManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("parsing %s at %s: %w", dailyManifestPath, c.SHA, err)
		}
		return &m, nil
	}
	return nil, fmt.Errorf("no commit recording daily build %d", number)
}

// fetchBuildRelease downloads the manifest from the build's GTNH-Daily-Builds release.
func fetchBuildRelease(ctx context.Context, tag, token string) (*DailyManifest, error) {
	var release struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	// "+" is legal in a path but some proxies read it as a space, so encode it.
	data, err := get(ctx, dailyBuildsReleaseURL+strings.ReplaceAll(url.PathEscape(tag), "+", "%2B"), token)
	if err != nil {
		return nil, fmt.Errorf("fetching daily build %s: %w", tag, err)
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return nil, fmt.Errorf("parsing daily build %s release: %w", tag, err)
	}

	assetURL := ""
	for _, a := range release.Assets {
		if strings.HasSuffix(a.Name, buildManifestSuffix) {
			assetURL = a.BrowserDownloadURL
			break
		}
	}
	if assetURL == "" {
		return nil, fmt.Errorf("daily build %s has no %s asset", tag, buildManifestSuffix)
	}

	// Asset downloads go through a CDN redirect and need no token.
	archive, err := get(ctx, assetURL, "")
	if err != nil {
		return nil, fmt.Errorf("downloading manifest of daily build %s: %w", tag, err)
	}
	m, err := parseZippedManifest(archive)
	if err != nil {
		return nil, fmt.Errorf("daily build %s: %w", tag, err)
	}
	return m, nil
}

// parseZippedManifest reads the first .json file of a manifest zip.
func parseZippedManifest(archive []byte) (*DailyManifest, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, fmt.Errorf("opening manifest zip: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || path.Ext(f.Name) != ".json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", f.Name, err)
		}
		var m DailyManifest
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", f.Name, err)
		}
		return &m, nil
	}
	return nil, fmt.Errorf("manifest zip has no .json file")
}

func get(ctx context.Context, u, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("HTTP %d: %w", resp.StatusCode, errNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}
