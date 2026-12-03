package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(b)),
		ContentLength: int64(len(b)),
	}
}

func bytesResponse(status int, data []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{"application/octet-stream"}},
		Body:          io.NopCloser(bytes.NewReader(data)),
		ContentLength: int64(len(data)),
	}
}

func buildZipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %q: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("write zip entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	return buf.Bytes()
}

func TestCompareVersionsAndIsNewer(t *testing.T) {
	cases := []struct {
		cur   string
		lat   string
		newer bool
	}{
		{"1.0.0", "1.0.1", true},
		{"v1.0.0", "1.1.0", true},
		{"1.2.0", "v1.10.0", true},
		{"1.2", "1.2.1", true},
		{"1.0.0-rc.1", "1.0.0", true},
		{"1.0.0-rc.1", "1.0.0-rc.2", true},
		{"1.0.0-1", "1.0.0-alpha", true},
		{"1.0.0", "1.0.0", false},
		{"v1.2.0", "1.2.0+build123", false},
		{"1.3.0", "1.2.9", false},
		{"1.0.0", "1.0.0-rc.1", false},
	}

	for _, tc := range cases {
		got, err := IsNewer(tc.cur, tc.lat)
		if err != nil {
			t.Fatalf("IsNewer(%q, %q) unexpected error: %v", tc.cur, tc.lat, err)
		}
		if got != tc.newer {
			t.Fatalf("IsNewer(%q, %q) = %v, want %v", tc.cur, tc.lat, got, tc.newer)
		}
	}

	invalid := []string{"", "v", "1", "1.2.3.4", "a.b.c", "1.0.0-"}
	for _, s := range invalid {
		if _, err := ParseVersion(s); err == nil {
			t.Fatalf("ParseVersion(%q) expected error, got nil", s)
		}
	}
}

func TestSelectWindowsAsset(t *testing.T) {
	assets := []ReleaseAsset{
		{Name: "EduPDF-v1.1.0-linux-amd64.tar.gz", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/linux.tar.gz"},
		{Name: "EduPDF-v1.1.0-linux-x64.zip", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/linux.zip"},
		{Name: "EduPDF-v1.1.0-windows-arm64.exe", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/arm64.exe"},
		{Name: "EduPDF-windows-x64.zip", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-windows-x64.zip", Size: 5678},
		{Name: "EduPDF-v1.1.0-windows-x64.exe", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/x64.exe", Size: 1234},
		{Name: "SHA256SUMS.txt", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/SHA256SUMS.txt"},
	}

	asset, checksumURL, ok := SelectWindowsAsset(assets)
	if !ok {
		t.Fatal("expected windows asset to be selected")
	}
	if asset.Name != "EduPDF-windows-x64.zip" {
		t.Fatalf("selected %q, want EduPDF-windows-x64.zip", asset.Name)
	}
	if checksumURL != "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/SHA256SUMS.txt" {
		t.Fatalf("unexpected checksumURL: %q", checksumURL)
	}

	fallbackAssets := []ReleaseAsset{
		{Name: "에듀PDF.exe", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe"},
		{Name: "에듀PDF.exe.sha256", BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe.sha256"},
	}
	asset2, checksum2, ok2 := SelectWindowsAsset(fallbackAssets)
	if !ok2 || asset2.Name != "에듀PDF.exe" {
		t.Fatalf("expected fallback 에듀PDF.exe, got ok=%v name=%q", ok2, asset2.Name)
	}
	if checksum2 == "" {
		t.Fatal("expected per-asset .sha256 checksum URL")
	}
}

func TestValidateDownloadURL(t *testing.T) {
	valid := []string{
		"https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe",
		"https://objects.githubusercontent.com/github-production-release-asset/123/test.exe",
		"https://release-assets.githubusercontent.com/some/path",
	}
	for _, u := range valid {
		if err := ValidateDownloadURL(u, false); err != nil {
			t.Fatalf("expected valid URL %q, got error: %v", u, err)
		}
	}

	invalid := []string{
		"http://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe",
		"https://evil.example.com/EduPDF.exe",
		"file:///C:/temp/EduPDF.exe",
		"https://github.com.evil.com/test.exe",
	}
	for _, u := range invalid {
		if err := ValidateDownloadURL(u, false); err == nil {
			t.Fatalf("expected error for invalid URL %q", u)
		}
	}
}

func TestCheckUpdate(t *testing.T) {
	t.Run("newer release available", func(t *testing.T) {
		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/repos/n3wr1ch/EduPDF/releases/latest" {
					return bytesResponse(http.StatusNotFound, nil), nil
				}
				return jsonResponse(http.StatusOK, githubRelease{
					TagName:     "v1.1.0",
					Name:        "EduPDF v1.1.0",
					Body:        "- 자동 업데이트 기능 추가",
					PublishedAt: "2026-12-03T01:00:00Z",
					HTMLURL:     "https://github.com/n3wr1ch/EduPDF/releases/tag/v1.1.0",
					Assets: []ReleaseAsset{
						{
							Name:               "EduPDF-v1.1.0-windows-x64.exe",
							BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-v1.1.0-windows-x64.exe",
							Size:               2048,
							Digest:             "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
						},
					},
				}), nil
			}),
		}

		info, err := u.Check(context.Background())
		if err != nil {
			t.Fatalf("Check failed: %v", err)
		}
		if !info.Available || info.LatestVersion != "1.1.0" || info.CurrentVersion != "1.0.0" {
			t.Fatalf("unexpected UpdateInfo: %+v", info)
		}
		if info.AssetName != "EduPDF-v1.1.0-windows-x64.exe" || info.AssetSize != 2048 {
			t.Fatalf("unexpected asset info: %+v", info)
		}
	})

	t.Run("already up to date", func(t *testing.T) {
		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, githubRelease{
					TagName: "v1.0.0",
					Assets: []ReleaseAsset{
						{
							Name:               "EduPDF-v1.0.0-windows-x64.exe",
							BrowserDownloadURL: "https://github.com/n3wr1ch/EduPDF/releases/download/v1.0.0/EduPDF-v1.0.0-windows-x64.exe",
						},
					},
				}), nil
			}),
		}

		info, err := u.Check(context.Background())
		if err != nil {
			t.Fatalf("Check failed: %v", err)
		}
		if info.Available {
			t.Fatalf("expected Available=false, got true")
		}
	})

	t.Run("404 no releases yet", func(t *testing.T) {
		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusNotFound, nil), nil
			}),
		}

		info, err := u.Check(context.Background())
		if err != nil {
			t.Fatalf("404 should not return error, got: %v", err)
		}
		if info.Available {
			t.Fatalf("expected Available=false on 404")
		}
	})
}

func TestDownloadAndReplace(t *testing.T) {
	newPayload := append([]byte("MZ\x90\x00"), []byte(strings.Repeat("NEW_BINARY_", 400))...)
	sum := sha256.Sum256(newPayload)
	validHex := hex.EncodeToString(sum[:])
	validDigest := "sha256:" + validHex

	t.Run("happy path with digest and cleanup", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		if err := os.WriteFile(exePath, origPayload, 0o755); err != nil {
			t.Fatalf("write fake exe: %v", err)
		}

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, newPayload), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-v1.1.0-windows-x64.exe",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-v1.1.0-windows-x64.exe",
			AssetSize:      int64(len(newPayload)),
			AssetDigest:    validDigest,
		}

		var stages []string
		var lastPct int
		err := u.DownloadAndReplace(context.Background(), info, exePath, func(p Progress) {
			if len(stages) == 0 || stages[len(stages)-1] != p.Stage {
				stages = append(stages, p.Stage)
			}
			if p.Percent < lastPct {
				t.Fatalf("progress percent went backwards: %d -> %d", lastPct, p.Percent)
			}
			lastPct = p.Percent
		})
		if err != nil {
			t.Fatalf("DownloadAndReplace failed: %v", err)
		}
		wantStages := []string{"connecting", "downloading", "verifying", "applying", "restarting"}
		if strings.Join(stages, ",") != strings.Join(wantStages, ",") {
			t.Fatalf("unexpected stage sequence: got %v, want %v", stages, wantStages)
		}
		if lastPct != 100 {
			t.Fatalf("expected final progress 100, got %d", lastPct)
		}

		gotBytes, err := os.ReadFile(exePath)
		if err != nil {
			t.Fatalf("read replaced exe: %v", err)
		}
		if string(gotBytes) != string(newPayload) {
			t.Fatalf("replaced binary content mismatch")
		}

		if err := CleanupOldBinary(exePath); err != nil {
			t.Fatalf("CleanupOldBinary failed: %v", err)
		}
		if _, err := os.Stat(exePath + ".old"); !os.IsNotExist(err) {
			t.Fatalf("expected .old file to be removed")
		}
	})

	t.Run("checksums file verification", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		_ = os.WriteFile(exePath, []byte("MZ_ORIGINAL_BINARY"), 0o755)

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "SHA256SUMS.txt") {
					return bytesResponse(http.StatusOK, []byte(validHex+"  EduPDF-v1.1.0-windows-x64.exe\n")), nil
				}
				return bytesResponse(http.StatusOK, newPayload), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-v1.1.0-windows-x64.exe",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-v1.1.0-windows-x64.exe",
			AssetSize:      int64(len(newPayload)),
			ChecksumURL:    "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/SHA256SUMS.txt",
		}

		if err := u.DownloadAndReplace(context.Background(), info, exePath, nil); err != nil {
			t.Fatalf("expected checksum file verification to succeed, got: %v", err)
		}
	})

	t.Run("sha256 mismatch keeps original exe intact", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		if err := os.WriteFile(exePath, origPayload, 0o755); err != nil {
			t.Fatalf("write fake exe: %v", err)
		}

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, newPayload), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-v1.1.0-windows-x64.exe",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe",
			AssetSize:      int64(len(newPayload)),
			AssetDigest:    "sha256:" + strings.Repeat("0", 64),
		}

		err := u.DownloadAndReplace(context.Background(), info, exePath, nil)
		if err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
		}

		gotBytes, _ := os.ReadFile(exePath)
		if string(gotBytes) != string(origPayload) {
			t.Fatalf("original binary was modified on failed verification")
		}
	})

	t.Run("non-MZ payload rejected", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		_ = os.WriteFile(exePath, origPayload, 0o755)

		badHTML := []byte("<html>404 Not Found</html>")
		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, badHTML), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF.exe",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe",
			AssetSize:      int64(len(badHTML)),
		}

		err := u.DownloadAndReplace(context.Background(), info, exePath, nil)
		if err == nil || !strings.Contains(err.Error(), "실행 파일") {
			t.Fatalf("expected non-MZ payload error, got: %v", err)
		}
		gotBytes, _ := os.ReadFile(exePath)
		if string(gotBytes) != string(origPayload) {
			t.Fatalf("original binary changed after invalid PE rejection")
		}
	})

	t.Run("http 500 rejected", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		_ = os.WriteFile(exePath, origPayload, 0o755)

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusInternalServerError, nil), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF.exe",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF.exe",
		}

		err := u.DownloadAndReplace(context.Background(), info, exePath, nil)
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected HTTP 500 error, got: %v", err)
		}
	})

	t.Run("zip archive with exe and valid sha256 digest", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		_ = os.WriteFile(exePath, origPayload, 0o755)

		zipBytes := buildZipBytes(t, map[string][]byte{
			"에듀PDF.exe": newPayload,
		})
		zipSum := sha256.Sum256(zipBytes)
		zipDigest := "sha256:" + hex.EncodeToString(zipSum[:])

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, zipBytes), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-windows-x64.zip",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-windows-x64.zip",
			AssetSize:      int64(len(zipBytes)),
			AssetDigest:    zipDigest,
		}

		var zipLastPct int
		if err := u.DownloadAndReplace(context.Background(), info, exePath, func(p Progress) {
			if p.Percent < zipLastPct {
				t.Fatalf("zip progress went backwards: %d -> %d", zipLastPct, p.Percent)
			}
			zipLastPct = p.Percent
		}); err != nil {
			t.Fatalf("ZIP DownloadAndReplace failed: %v", err)
		}
		if zipLastPct != 100 {
			t.Fatalf("expected final zip progress 100, got %d", zipLastPct)
		}

		gotBytes, err := os.ReadFile(exePath)
		if err != nil {
			t.Fatalf("read replaced exe: %v", err)
		}
		if string(gotBytes) != string(newPayload) {
			t.Fatalf("extracted exe content mismatch")
		}

		if err := CleanupOldBinary(exePath); err != nil {
			t.Fatalf("CleanupOldBinary failed: %v", err)
		}
		if matches, _ := filepath.Glob(filepath.Join(dir, ".edupdf-*.tmp")); len(matches) != 0 {
			t.Fatalf("expected all temp files cleaned up, left: %v", matches)
		}
	})

	t.Run("zip archive without exe rejected", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		_ = os.WriteFile(exePath, origPayload, 0o755)

		zipBytes := buildZipBytes(t, map[string][]byte{
			"README.txt": []byte("hello"),
		})

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, zipBytes), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-windows-x64.zip",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-windows-x64.zip",
			AssetSize:      int64(len(zipBytes)),
			AssetDigest:    fmt.Sprintf("sha256:%x", sha256.Sum256(zipBytes)),
		}

		err := u.DownloadAndReplace(context.Background(), info, exePath, nil)
		if err == nil || !strings.Contains(err.Error(), "실행 파일(.exe)이 없습니다") {
			t.Fatalf("expected missing exe in zip error, got: %v", err)
		}
		gotBytes, _ := os.ReadFile(exePath)
		if string(gotBytes) != string(origPayload) {
			t.Fatalf("original binary changed after invalid zip")
		}
	})

	t.Run("zip archive with non-MZ exe rejected", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "에듀PDF.exe")
		origPayload := []byte("MZ_ORIGINAL_BINARY")
		_ = os.WriteFile(exePath, origPayload, 0o755)

		zipBytes := buildZipBytes(t, map[string][]byte{
			"에듀PDF.exe": []byte("NOT_AN_EXE"),
		})

		u := New("1.0.0")
		u.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, zipBytes), nil
			}),
		}

		info := &UpdateInfo{
			CurrentVersion: "1.0.0",
			LatestVersion:  "1.1.0",
			Available:      true,
			AssetName:      "EduPDF-windows-x64.zip",
			AssetURL:       "https://github.com/n3wr1ch/EduPDF/releases/download/v1.1.0/EduPDF-windows-x64.zip",
			AssetSize:      int64(len(zipBytes)),
			AssetDigest:    fmt.Sprintf("sha256:%x", sha256.Sum256(zipBytes)),
		}

		err := u.DownloadAndReplace(context.Background(), info, exePath, nil)
		if err == nil || !strings.Contains(err.Error(), "올바른 Windows 실행 파일") {
			t.Fatalf("expected invalid PE inside zip error, got: %v", err)
		}
		gotBytes, _ := os.ReadFile(exePath)
		if string(gotBytes) != string(origPayload) {
			t.Fatalf("original binary changed after invalid PE inside zip")
		}
	})
}

func TestDigestRequiresValidEvidence(t *testing.T) {
	u := New("1")
	for _, digest := range []string{"", "sha512:abc", "sha256:", "sha256:12", "sha256:" + strings.Repeat("z", 64)} {
		if err := u.verifyDigest(context.Background(), &UpdateInfo{AssetDigest: digest}, strings.Repeat("0", 64)); err == nil {
			t.Errorf("accepted %q", digest)
		}
	}
}

func TestCompatibleWindowsAssetsOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{{"windows-x86_64.zip", true}, {"windows-arm64.exe", false}, {"windows-i386.exe", false}, {"linux-x64.exe", false}, {"macos.exe", false}} {
		_, _, ok := SelectWindowsAsset([]ReleaseAsset{{Name: tc.name, BrowserDownloadURL: "https://github.com/test"}})
		if ok != tc.want {
			t.Errorf("%s selected=%v", tc.name, ok)
		}
	}
}

func TestWindowsAssetSeparatesVersionAndArchitectureTokens(t *testing.T) {
	fallback := ReleaseAsset{Name: "EduPDF.zip", BrowserDownloadURL: "https://github.com/test"}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"EduPDF-v1.0.386-windows-x64.exe", true},
		{"EduPDF.1.0.386.windows.amd64.exe", true},
		{"EduPDF_windows_x86_64.exe", true},
		{"EduPDF-windows-x86-64.exe", true},
		{"EduPDF-windows-arm.exe", false},
		{"EduPDF-v1.0.386-windows-386.exe", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asset := ReleaseAsset{Name: tc.name, BrowserDownloadURL: "https://github.com/test"}
			_, _, ok := SelectWindowsAsset([]ReleaseAsset{asset})
			if ok != tc.want {
				t.Fatalf("selected=%v, want %v", ok, tc.want)
			}
			if tc.want {
				chosen, _, _ := SelectWindowsAsset([]ReleaseAsset{fallback, asset})
				if chosen.Name != asset.Name {
					t.Errorf("selected %q over Windows x64 executable %q", chosen.Name, asset.Name)
				}
			}
		})
	}
}

func TestChecksumManifestRequiresNamedAsset(t *testing.T) {
	const asset = "EduPDF-windows-x64.zip"
	hash := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, content, assetName string
		want                     bool
	}{
		{"other asset", hash + "  other.zip", asset, false},
		{"other asset with spaces", hash + "  other " + asset, asset, false},
		{"selected asset", hash + "  *" + asset, asset, true},
		{"selected asset with spaces", hash + "  Edu PDF.zip", "Edu PDF.zip", true},
		{"bare hash", hash + "\n", asset, true},
		{"bare hash among entries", hash + "\n" + hash + "  other.zip", asset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseExpectedSHA256(tc.content, tc.assetName)
			if ok != tc.want || (ok && got != hash) {
				t.Errorf("checksum %q found=%v, want found=%v", got, ok, tc.want)
			}
		})
	}
}

func TestWindowsAssetRejectsJoinedWinARM64(t *testing.T) {
	fallback := ReleaseAsset{Name: "EduPDF.exe", BrowserDownloadURL: "https://github.com/test"}
	for _, token := range []string{"WinARM64", "WindowsARM64", "WinX86"} {
		asset := ReleaseAsset{Name: "EduPDF-" + token + ".zip", BrowserDownloadURL: "https://github.com/test"}
		if chosen, _, ok := SelectWindowsAsset([]ReleaseAsset{asset}); ok {
			t.Errorf("selected incompatible %q alone", chosen.Name)
		}
		if chosen, _, ok := SelectWindowsAsset([]ReleaseAsset{asset, fallback}); !ok || chosen.Name != fallback.Name {
			t.Errorf("selected %q (found=%v), want %q", chosen.Name, ok, fallback.Name)
		}
	}
	for _, token := range []string{"winx64", "winamd64", "windowsx64", "winx86-64"} {
		asset := ReleaseAsset{Name: "EduPDF-v1.0.386-win32-" + token + ".zip", BrowserDownloadURL: "https://github.com/test"}
		if _, _, ok := SelectWindowsAsset([]ReleaseAsset{asset}); !ok {
			t.Errorf("%q should qualify as x64 on win32", asset.Name)
		}
	}
}

func TestJoinedWinX64ExecutableOutranksGenericZip(t *testing.T) {
	fallback := ReleaseAsset{Name: "EduPDF.zip", BrowserDownloadURL: "https://github.com/test/portable.zip"}
	for _, name := range []string{"EduPDF-WinX64.exe", "EduPDF-Win-x64.exe"} {
		exe := ReleaseAsset{Name: name, BrowserDownloadURL: "https://github.com/test/" + name}
		chosen, _, ok := SelectWindowsAsset([]ReleaseAsset{fallback, exe})
		if !ok || chosen.Name != exe.Name {
			t.Errorf("selected %q (found=%v), want %q", chosen.Name, ok, exe.Name)
		}
	}
}

func TestSelfUpdateInstallsPortableAppWhenWinX64SetupIsAlsoPublished(t *testing.T) {
	portable := []byte("MZ_PORTABLE_APP")
	zipBytes := buildZipBytes(t, map[string][]byte{"에듀PDF.exe": portable})
	setupBytes := []byte("MZ_SETUP_WIZARD")
	asset := func(name string, body []byte) ReleaseAsset {
		return ReleaseAsset{
			Name:               name,
			BrowserDownloadURL: "https://github.com/test/" + name,
			Size:               int64(len(body)),
			Digest:             fmt.Sprintf("sha256:%x", sha256.Sum256(body)),
		}
	}
	archive := asset("EduPDF.zip", zipBytes)
	setup := asset("EduPDF-WinX64-Setup.exe", setupBytes)
	u := New("1.0.0")
	u.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case archive.BrowserDownloadURL:
			return bytesResponse(http.StatusOK, zipBytes), nil
		case setup.BrowserDownloadURL:
			return bytesResponse(http.StatusOK, setupBytes), nil
		default:
			return bytesResponse(http.StatusNotFound, nil), nil
		}
	})}

	for _, assets := range [][]ReleaseAsset{{archive, setup}, {setup, archive}} {
		t.Run(assets[0].Name+" first", func(t *testing.T) {
			chosen, _, found := SelectWindowsAsset(assets)
			if !found {
				t.Fatal("portable update not found")
			}
			target := filepath.Join(t.TempDir(), "에듀PDF.exe")
			if err := os.WriteFile(target, []byte("MZ_OLD_APP"), 0o755); err != nil {
				t.Fatal(err)
			}
			info := &UpdateInfo{
				Available:   true,
				AssetName:   chosen.Name,
				AssetURL:    chosen.BrowserDownloadURL,
				AssetSize:   chosen.Size,
				AssetDigest: chosen.Digest,
			}
			if err := u.DownloadAndReplace(context.Background(), info, target, nil); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, portable) {
				t.Errorf("installed %q from %s, want %q", got, chosen.Name, portable)
			}
		})
	}
	if _, _, found := SelectWindowsAsset([]ReleaseAsset{setup}); found {
		t.Error("selected the setup wizard as the only update")
	}
}

func TestSelfUpdateSkipsInstallerArchive(t *testing.T) {
	const portableName = "EduPDF.zip"
	const setupName = "EduPDF-WinX64-Setup.zip"
	existing := []byte("MZ_OLD_APP")
	portable := []byte("MZ_PORTABLE_APP")
	portableZIP := buildZipBytes(t, map[string][]byte{"에듀PDF.exe": portable})
	setupZIP := buildZipBytes(t, map[string][]byte{"EduPDF-Setup.exe": []byte("MZ_SETUP_WIZARD")})

	for _, tc := range []struct {
		name          string
		assetNames    []string
		genericZIP    []byte
		wantErr       bool
		wantInstalled []byte
	}{
		{"portable first", []string{portableName, setupName}, portableZIP, false, portable},
		{"installer first", []string{setupName, portableName}, portableZIP, false, portable},
		{"generic ZIP with installer only", []string{portableName}, setupZIP, true, existing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payloads := map[string][]byte{portableName: tc.genericZIP, setupName: setupZIP}
			var assets []ReleaseAsset
			for _, name := range tc.assetNames {
				body := payloads[name]
				assets = append(assets, ReleaseAsset{
					Name: name, BrowserDownloadURL: "https://github.com/test/" + name,
					Size: int64(len(body)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body)),
				})
			}
			chosen, _, ok := SelectWindowsAsset(assets)
			if !ok {
				t.Fatal("generic ZIP not selected")
			}
			u := New("1.0.0")
			u.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, ok := payloads[strings.TrimPrefix(r.URL.Path, "/test/")]
				if !ok {
					return bytesResponse(http.StatusNotFound, nil), nil
				}
				return bytesResponse(http.StatusOK, body), nil
			})}
			target := filepath.Join(t.TempDir(), "에듀PDF.exe")
			if err := os.WriteFile(target, existing, 0o755); err != nil {
				t.Fatal(err)
			}
			info := &UpdateInfo{
				Available: true, AssetName: chosen.Name, AssetURL: chosen.BrowserDownloadURL,
				AssetSize: chosen.Size, AssetDigest: chosen.Digest,
			}
			err := u.DownloadAndReplace(context.Background(), info, target, nil)
			if (err != nil) != tc.wantErr {
				t.Errorf("DownloadAndReplace(%q) error = %v, wantErr %t", chosen.Name, err, tc.wantErr)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.wantInstalled) {
				t.Errorf("after update with %q, destination = %q, want %q", chosen.Name, got, tc.wantInstalled)
			}
		})
	}
}

func TestWindowsAssetExcludesInstallerTokens(t *testing.T) {
	for _, token := range []string{"Installer", "INSTALL", "Uninstall", "Uninstaller", "Uninst", "NSIS", "Inno", "EduPDFSetup", "EduPDFInstaller"} {
		name := "EduPDF-" + token + "-WinX64.exe"
		if _, _, found := SelectWindowsAsset([]ReleaseAsset{{Name: name, BrowserDownloadURL: "https://github.com/test/" + name}}); found {
			t.Errorf("selected %q", name)
		}
	}
}

func TestChecksumPrefersExactAssetOverOtherDirectory(t *testing.T) {
	const asset = "EduPDF.zip"
	hash := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64) + "  arm64/" + asset
	exact := hash + "  " + asset
	for _, tc := range []struct{ name, manifest string }{
		{"directory first", other + "\n" + exact},
		{"directory last", exact + "\n" + other},
		{"current directory", other + "\n" + hash + "  *./EDUPDF.ZIP"},
		{"windows current directory", other + "\n" + hash + `  *.\EduPDF.zip`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := parseExpectedSHA256(tc.manifest, asset); !ok || got != hash {
				t.Errorf("parsed hash %q (found=%v), want %q", got, ok, hash)
			}
			u := New("1")
			u.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return bytesResponse(http.StatusOK, []byte(tc.manifest)), nil
			})}
			if err := u.verifyDigest(context.Background(), &UpdateInfo{AssetName: asset, ChecksumURL: "https://github.com/checksum"}, hash); err != nil {
				t.Errorf("verifyDigest: %v", err)
			}
		})
	}
	if _, ok := parseExpectedSHA256(other, asset); ok {
		t.Error("accepted the hash of a file in another directory")
	}
}

func TestChecksumRejectsUntrustedRedirect(t *testing.T) {
	u := New("1")
	hash := strings.Repeat("a", 64)
	u.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "github.com" {
			res := bytesResponse(302, nil)
			res.Header.Set("Location", "https://example.org/checksum")
			return res, nil
		}
		return bytesResponse(200, []byte(hash)), nil
	})}
	if err := u.verifyDigest(context.Background(), &UpdateInfo{ChecksumURL: "https://github.com/checksum"}, hash); err == nil {
		t.Fatal("followed untrusted checksum redirect")
	}
}

type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (b stalledBody) Close() error             { return nil }

func TestDownloadCancelsIdleBody(t *testing.T) {
	path := filepath.Join(t.TempDir(), "original.exe")
	if err := os.WriteFile(path, []byte("MZ-original"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		u := New("1")
		u.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			res := bytesResponse(200, nil)
			res.Body = stalledBody{r.Context()}
			return res, nil
		})}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := u.DownloadAndReplace(ctx, &UpdateInfo{Available: true, AssetURL: "https://github.com/example.exe"}, path, nil)
		if err == nil || time.Since(start) != 30*time.Second {
			t.Fatalf("idle body ended after %v: %v", time.Since(start), err)
		}
	})
}

func TestChecksumUsesConfiguredBodyIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := New("1")
		u.BodyIdleTimeout = time.Second
		u.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := bytesResponse(200, nil)
			resp.Body = stalledBody{r.Context()}
			return resp, nil
		})}
		start := time.Now()
		err := u.verifyDigest(context.Background(), &UpdateInfo{ChecksumURL: "https://github.com/checksum"}, strings.Repeat("a", 64))
		if err == nil || time.Since(start) != time.Second {
			t.Fatalf("checksum idle after %v: %v", time.Since(start), err)
		}
	})
}
