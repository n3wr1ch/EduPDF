package updater

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultBodyIdleTimeout = 30 * time.Second
	DefaultOwner           = "n3wr1ch"
	DefaultRepo            = "EduPDF"
	DefaultAPIBaseURL      = "https://api.github.com"
	DefaultReleasesURL     = "https://github.com/n3wr1ch/EduPDF/releases/latest"
)

// UpdateInfo describes the result of checking GitHub Releases for a newer version.
type UpdateInfo struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	Available      bool   `json:"available"`
	ReleaseName    string `json:"releaseName"`
	ReleaseNotes   string `json:"releaseNotes"`
	PublishedAt    string `json:"publishedAt"`
	ReleaseURL     string `json:"releaseUrl"`
	AssetName      string `json:"assetName"`
	AssetURL       string `json:"assetUrl"`
	AssetSize      int64  `json:"assetSize"`
	AssetDigest    string `json:"assetDigest"`
	ChecksumURL    string `json:"checksumUrl"`
}

// Progress reports download, verification, and binary replacement progress.
type Progress struct {
	Stage      string `json:"stage"`
	Percent    int    `json:"percent"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	SpeedBps   int64  `json:"speedBps"`
	Message    string `json:"message"`
}

// ReleaseAsset represents a single asset attached to a GitHub release.
type ReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
}

type githubRelease struct {
	TagName     string         `json:"tag_name"`
	Name        string         `json:"name"`
	Body        string         `json:"body"`
	PublishedAt string         `json:"published_at"`
	HTMLURL     string         `json:"html_url"`
	Draft       bool           `json:"draft"`
	Prerelease  bool           `json:"prerelease"`
	Assets      []ReleaseAsset `json:"assets"`
}

// Updater checks and applies self-updates from GitHub Releases.
type Updater struct {
	Owner                string
	Repo                 string
	CurrentVersion       string
	APIBaseURL           string
	HTTPClient           *http.Client
	AllowInsecureForTest bool
	BodyIdleTimeout      time.Duration
}

// New creates an Updater configured for the EduPDF GitHub repository.
func New(currentVersion string) *Updater {
	ver := NormalizeVersion(currentVersion)
	if ver == "" {
		ver = "1.0.0"
	}
	return &Updater{
		BodyIdleTimeout: defaultBodyIdleTimeout,
		Owner:           DefaultOwner,
		Repo:            DefaultRepo,
		CurrentVersion:  ver,
		APIBaseURL:      DefaultAPIBaseURL,
	}
}

// Check queries GitHub Releases for the latest release and reports whether an update is available.
func (u *Updater) Check(ctx context.Context) (*UpdateInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}

	cur := NormalizeVersion(u.CurrentVersion)
	if cur == "" {
		cur = "1.0.0"
	}

	baseURL := strings.TrimRight(u.APIBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/latest", baseURL, u.Owner, u.Repo)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("업데이트 요청 생성 실패: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "EduPDF/"+cur)

	resp, err := u.apiClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("업데이트 서버에 연결하지 못했습니다: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		return &UpdateInfo{
			CurrentVersion: cur,
			LatestVersion:  cur,
			Available:      false,
			ReleaseURL:     DefaultReleasesURL,
		}, nil
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub API 요청 한도를 초과했습니다. 잠시 후 다시 시도해 주세요")
	case http.StatusOK:
	default:
		return nil, fmt.Errorf("업데이트 확인 중 서버 오류(HTTP %d)가 발생했습니다", resp.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("릴리스 정보를 읽지 못했습니다: %w", err)
	}

	latest := NormalizeVersion(rel.TagName)
	if latest == "" {
		latest = cur
	}

	releaseURL := strings.TrimSpace(rel.HTMLURL)
	if releaseURL == "" {
		releaseURL = DefaultReleasesURL
	}

	info := &UpdateInfo{
		CurrentVersion: cur,
		LatestVersion:  latest,
		Available:      false,
		ReleaseName:    strings.TrimSpace(rel.Name),
		ReleaseNotes:   strings.TrimSpace(rel.Body),
		PublishedAt:    strings.TrimSpace(rel.PublishedAt),
		ReleaseURL:     releaseURL,
	}
	if info.ReleaseName == "" {
		info.ReleaseName = "v" + latest
	}

	if rel.Draft || rel.Prerelease {
		return info, nil
	}

	newer, err := IsNewer(cur, latest)
	if err != nil {
		return nil, err
	}

	asset, checksumURL, ok := SelectWindowsAsset(rel.Assets)
	if ok {
		info.AssetName = asset.Name
		info.AssetURL = asset.BrowserDownloadURL
		info.AssetSize = asset.Size
		info.AssetDigest = strings.TrimSpace(asset.Digest)
		info.ChecksumURL = checksumURL
	}

	info.Available = newer && ok && info.AssetURL != ""
	return info, nil
}

// SelectWindowsAsset chooses the best Windows x64 archive/executable asset and optional checksum file URL.
func SelectWindowsAsset(assets []ReleaseAsset) (ReleaseAsset, string, bool) {
	var tier1Zip []ReleaseAsset
	var tier2Exe []ReleaseAsset
	var tier3Zip []ReleaseAsset
	var tier4Exe []ReleaseAsset

	for _, asset := range assets {
		lower := strings.ToLower(strings.TrimSpace(asset.Name))
		if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
			continue
		}
		isZip := strings.HasSuffix(lower, ".zip")
		isExe := strings.HasSuffix(lower, ".exe")
		if !isZip && !isExe {
			continue
		}
		if isInstallerExecutable(lower) {
			continue
		}

		isOtherOS := strings.Contains(lower, "linux") || strings.Contains(lower, "darwin") ||
			strings.Contains(lower, "macos") || strings.Contains(lower, "osx")
		isX64, isWin, compatible := windowsAssetArchitecture(lower)
		isWindowsX64 := isWin && isX64

		if isOtherOS || !compatible {
			continue
		}

		switch {
		case isZip && isWindowsX64:
			tier1Zip = append(tier1Zip, asset)
		case isExe && isWindowsX64:
			tier2Exe = append(tier2Exe, asset)
		case isZip:
			tier3Zip = append(tier3Zip, asset)
		case isExe:
			tier4Exe = append(tier4Exe, asset)
		}
	}

	var chosen ReleaseAsset
	var found bool
	switch {
	case len(tier1Zip) > 0:
		chosen, found = tier1Zip[0], true
	case len(tier2Exe) > 0:
		chosen, found = tier2Exe[0], true
	case len(tier3Zip) > 0:
		chosen, found = tier3Zip[0], true
	case len(tier4Exe) > 0:
		chosen, found = tier4Exe[0], true
	}

	if !found {
		return ReleaseAsset{}, "", false
	}

	checksumURL := findChecksumURL(assets, chosen.Name)
	return chosen, checksumURL, true
}

func isInstallerExecutable(lowerName string) bool {
	tokens := strings.FieldsFunc(lowerName, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, token := range tokens {
		switch token {
		case "install", "uninstall", "uninst", "nsis", "inno":
			return true
		}
		if strings.HasSuffix(token, "setup") || strings.HasSuffix(token, "installer") {
			return true
		}
	}
	return false
}

// Split off a joined Windows prefix, keeping dotted versions and x86-64 aliases intact.
var assetNameToken = regexp.MustCompile(`(windows|win)?(x86[-_]64|v?[0-9]+(?:\.[0-9]+)+|[^-_.]+)(?:[-_.]+|$)`)

func windowsAssetArchitecture(lowerName string) (x64, isWin, compatible bool) {
	isWin = strings.Contains(lowerName, "windows")
	compatible = true
	var win32 bool
	for _, match := range assetNameToken.FindAllStringSubmatch(lowerName, -1) {
		switch match[2] {
		case "win":
			isWin = true
		case "amd64", "x64", "x86_64", "x86-64":
			x64 = true
		case "arm", "arm32", "arm64", "arm64ec", "aarch64", "armv7", "armv7l", "armhf", "armel",
			"x86", "386", "i386", "i686":
			compatible = false
		case "32", "64":
			if match[2] == "32" && match[1] != "" {
				win32 = true
			}
		case "32bit":
			win32 = true
		default:
			continue
		}
		isWin = isWin || match[1] != ""
	}
	return x64, isWin, compatible && (x64 || !win32)
}

func findChecksumURL(assets []ReleaseAsset, assetName string) string {
	targetLower := strings.ToLower(assetName + ".sha256")
	for _, asset := range assets {
		if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
			continue
		}
		if strings.ToLower(strings.TrimSpace(asset.Name)) == targetLower {
			return asset.BrowserDownloadURL
		}
	}
	for _, asset := range assets {
		if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(asset.Name))
		if lower == "sha256sums.txt" || lower == "checksums.txt" {
			return asset.BrowserDownloadURL
		}
	}
	return ""
}

// ValidateDownloadURL ensures update downloads use HTTPS on trusted GitHub hosts (or loopback in tests).
func ValidateDownloadURL(rawURL string, allowInsecure bool) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("잘못된 다운로드 URL입니다: %w", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return fmt.Errorf("다운로드 URL에 호스트가 없습니다")
	}

	if allowInsecure {
		if scheme == "https" {
			return nil
		}
		if scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
			return nil
		}
		return fmt.Errorf("허용되지 않은 테스트 URL입니다: %s", rawURL)
	}

	if scheme != "https" {
		return fmt.Errorf("보안 연결(HTTPS)이 아닌 다운로드 URL은 허용되지 않습니다")
	}
	if host == "github.com" || host == "api.github.com" || strings.HasSuffix(host, ".githubusercontent.com") {
		return nil
	}
	return fmt.Errorf("신뢰할 수 없는 다운로드 도메인입니다: %s", host)
}

// DownloadAndReplace downloads the release executable, verifies PE header/size/SHA-256, and atomically replaces targetExePath.
func (u *Updater) DownloadAndReplace(ctx context.Context, info *UpdateInfo, targetExePath string, onProgress func(Progress)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if info == nil || !info.Available || strings.TrimSpace(info.AssetURL) == "" {
		return fmt.Errorf("적용할 새 업데이트가 없습니다")
	}
	if err := ValidateDownloadURL(info.AssetURL, u.AllowInsecureForTest); err != nil {
		return err
	}

	exePath, err := ResolveExecutablePath(targetExePath)
	if err != nil {
		return fmt.Errorf("실행 파일 경로를 확인할 수 없습니다: %w", err)
	}

	exeDir := filepath.Dir(exePath)
	// Create the staging file in the same directory so os.Rename stays on the same volume on Windows.
	tmpFile, err := os.CreateTemp(exeDir, ".edupdf-update-*.tmp")
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("현재 실행 폴더에 쓰기 권한이 없어 자동 교체할 수 없습니다. 브라우저에서 직접 다운로드해 주세요")
		}
		return fmt.Errorf("업데이트 임시 파일을 생성하지 못했습니다: %w", err)
	}
	tmpPath := tmpFile.Name()
	tmpClosed := false
	cleanupTmp := true
	defer func() {
		if !tmpClosed {
			_ = tmpFile.Close()
		}
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	var emitMu sync.Mutex
	emit := func(p Progress) {
		if onProgress == nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		onProgress(p)
	}

	emit(Progress{
		Stage:   "connecting",
		Percent: 0,
		Total:   info.AssetSize,
		Message: fmt.Sprintf("v%s 다운로드 서버 연결 중...", info.LatestVersion),
	})

	downloadCtx, cancelDownload := context.WithCancel(ctx)
	defer cancelDownload()
	req, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, info.AssetURL, nil)
	if err != nil {
		return fmt.Errorf("다운로드 요청 생성 실패: %w", err)
	}
	req.Header.Set("User-Agent", "EduPDF/"+NormalizeVersion(u.CurrentVersion))

	heartbeatDone := make(chan struct{})
	var hbOnce sync.Once
	stopHeartbeat := func() {
		hbOnce.Do(func() {
			close(heartbeatDone)
		})
	}
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		startWait := time.Now()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				secs := int(time.Since(startWait).Seconds())
				if secs < 1 {
					secs = 1
				}
				emit(Progress{
					Stage:   "connecting",
					Percent: 2,
					Total:   info.AssetSize,
					Message: fmt.Sprintf("GitHub 다운로드 서버 응답 대기 중... (%d초)", secs),
				})
			}
		}
	}()

	resp, err := u.downloadClient(func() {
		emit(Progress{
			Stage:   "connecting",
			Percent: 3,
			Total:   info.AssetSize,
			Message: "다운로드 서버로 연결 중...",
		})
	}).Do(req)
	stopHeartbeat()
	hbWG.Wait()
	if err != nil {
		return fmt.Errorf("업데이트 파일 다운로드에 실패했습니다: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("업데이트 다운로드 서버 오류(HTTP %d)", resp.StatusCode)
	}

	totalSize := info.AssetSize
	if resp.ContentLength > 0 {
		totalSize = resp.ContentLength
	}

	emit(Progress{
		Stage:   "downloading",
		Percent: 5,
		Total:   totalSize,
		Message: fmt.Sprintf("v%s 다운로드 시작...", info.LatestVersion),
	})

	hasher := sha256.New()
	buf := make([]byte, 32*1024)
	var written int64
	var speedBps int64
	downloadStart := time.Now()
	lastPercent := 5
	lastEmit := time.Time{}

	reader := u.idleReader(resp.Body, cancelDownload)
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, wErr := tmpFile.Write(chunk); wErr != nil {
				return fmt.Errorf("업데이트 파일 저장 중 오류가 발생했습니다: %w", wErr)
			}
			_, _ = hasher.Write(chunk)
			written += int64(n)

			pct := 5
			if totalSize > 0 {
				pct = 5 + int((written*80)/totalSize)
				if pct > 85 {
					pct = 85
				}
			}
			if elapsed := time.Since(downloadStart); elapsed >= 150*time.Millisecond && written > 0 {
				speedBps = int64(float64(written) / elapsed.Seconds())
			}
			now := time.Now()
			if pct != lastPercent || lastEmit.IsZero() || now.Sub(lastEmit) >= 80*time.Millisecond {
				lastPercent = pct
				lastEmit = now
				emit(Progress{
					Stage:      "downloading",
					Percent:    pct,
					Downloaded: written,
					Total:      totalSize,
					SpeedBps:   speedBps,
					Message:    fmt.Sprintf("v%s 업데이트를 내려받는 중...", info.LatestVersion),
				})
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("다운로드 중 연결이 끊어졌습니다: %w", readErr)
		}
	}

	if lastPercent < 85 {
		emit(Progress{
			Stage:      "downloading",
			Percent:    85,
			Downloaded: written,
			Total:      totalSize,
			SpeedBps:   speedBps,
			Message:    fmt.Sprintf("v%s 업데이트를 내려받는 중...", info.LatestVersion),
		})
	}

	emit(Progress{
		Stage:      "verifying",
		Percent:    87,
		Downloaded: written,
		Total:      totalSize,
		Message:    "다운로드 파일 무결성을 검증하는 중...",
	})

	if totalSize > 0 && written != totalSize {
		return fmt.Errorf("다운로드 파일 크기가 일치하지 않습니다 (%d / %d bytes)", written, totalSize)
	}

	var header [4]byte
	hdrN, hdrErr := tmpFile.ReadAt(header[:], 0)
	if hdrN < 2 || (hdrErr != nil && !errors.Is(hdrErr, io.EOF)) {
		return fmt.Errorf("다운로드된 업데이트 파일이 손상되었습니다")
	}

	isZip := strings.HasSuffix(strings.ToLower(strings.TrimSpace(info.AssetName)), ".zip") ||
		(hdrN >= 4 && header[0] == 'P' && header[1] == 'K' && header[2] == 0x03 && header[3] == 0x04)

	if isZip {
		if hdrN < 4 || header[0] != 'P' || header[1] != 'K' || header[2] != 0x03 || header[3] != 0x04 {
			return fmt.Errorf("다운로드된 파일이 올바른 ZIP 압축 파일이 아닙니다")
		}
	} else if header[0] != 'M' || header[1] != 'Z' {
		return fmt.Errorf("다운로드된 파일이 올바른 Windows 실행 파일(.exe)이 아닙니다")
	}

	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if err := u.verifyDigest(ctx, info, actualHash); err != nil {
		return err
	}

	if !isZip {
		if err := tmpFile.Sync(); err != nil {
			return fmt.Errorf("임시 파일 디스크 기록 실패: %w", err)
		}
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("임시 파일 닫기 실패: %w", err)
	}
	tmpClosed = true

	replaceSrcPath := tmpPath
	cleanupExtracted := false
	var extractedPath string
	defer func() {
		if cleanupExtracted && extractedPath != "" {
			_ = os.Remove(extractedPath)
		}
	}()

	if isZip {
		emit(Progress{
			Stage:      "verifying",
			Percent:    88,
			Downloaded: written,
			Total:      totalSize,
			Message:    "압축 파일에서 실행 파일을 추출하는 중...",
		})
		lastExtractPct := 88
		lastExtractEmit := time.Time{}
		extractedPath, err = extractExeFromZip(tmpPath, exeDir, func(extracted, uncompressed int64) {
			pct := 88
			if uncompressed > 0 {
				pct = 88 + int((extracted*8)/uncompressed)
				if pct > 96 {
					pct = 96
				}
			}
			now := time.Now()
			if pct != lastExtractPct || lastExtractEmit.IsZero() || now.Sub(lastExtractEmit) >= 80*time.Millisecond {
				lastExtractPct = pct
				lastExtractEmit = now
				emit(Progress{
					Stage:      "verifying",
					Percent:    pct,
					Downloaded: written,
					Total:      totalSize,
					Message:    "압축 파일에서 실행 파일을 추출하는 중...",
				})
			}
		})
		if err != nil {
			return err
		}
		cleanupExtracted = true
		replaceSrcPath = extractedPath
	}

	emit(Progress{
		Stage:      "applying",
		Percent:    97,
		Downloaded: written,
		Total:      totalSize,
		Message:    "실행 파일 교체 및 적용 준비 중...",
	})

	oldPath := exePath + ".old"
	_ = os.Remove(oldPath)

	if err := os.Rename(exePath, oldPath); err != nil {
		return fmt.Errorf("기존 실행 파일을 교체 준비하지 못했습니다: %w", err)
	}
	if err := os.Rename(replaceSrcPath, exePath); err != nil {
		_ = os.Rename(oldPath, exePath)
		return fmt.Errorf("새 실행 파일을 배치하지 못했습니다: %w", err)
	}
	if isZip {
		cleanupExtracted = false
	} else {
		cleanupTmp = false
	}

	emit(Progress{
		Stage:      "restarting",
		Percent:    100,
		Downloaded: written,
		Total:      totalSize,
		Message:    "업데이트 완료! 앱을 재시작하는 중...",
	})

	return nil
}

func extractExeFromZip(zipPath string, exeDir string, onExtract func(extracted, uncompressed int64)) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("업데이트 ZIP 파일을 열지 못했습니다: %w", err)
	}
	defer zr.Close()

	var chosen *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		norm := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasPrefix(norm, "__MACOSX/") || strings.Contains(norm, "../") || strings.HasPrefix(norm, "/") {
			continue
		}
		base := filepath.Base(norm)
		lowerBase := strings.ToLower(base)
		if !strings.HasSuffix(lowerBase, ".exe") || isInstallerExecutable(lowerBase) {
			continue
		}
		if strings.EqualFold(base, "에듀PDF.exe") {
			chosen = f
			break
		}
		if chosen == nil {
			chosen = f
		}
	}

	if chosen == nil {
		return "", fmt.Errorf("ZIP 압축 파일 안에 Windows 실행 파일(.exe)이 없습니다")
	}

	rc, err := chosen.Open()
	if err != nil {
		return "", fmt.Errorf("ZIP 내 실행 파일을 읽지 못했습니다: %w", err)
	}
	defer rc.Close()

	outFile, err := os.CreateTemp(exeDir, ".edupdf-extract-*.tmp")
	if err != nil {
		return "", fmt.Errorf("압축 해제용 임시 파일을 생성하지 못했습니다: %w", err)
	}
	outPath := outFile.Name()
	outClosed := false
	cleanupOut := true
	defer func() {
		if !outClosed {
			_ = outFile.Close()
		}
		if cleanupOut {
			_ = os.Remove(outPath)
		}
	}()

	const maxExeBytes = 200 << 20
	uncompressedSize := int64(chosen.UncompressedSize64)
	limitR := io.LimitReader(rc, maxExeBytes+1)
	buf := make([]byte, 32*1024)
	var written int64
	for {
		n, readErr := limitR.Read(buf)
		if n > 0 {
			if _, wErr := outFile.Write(buf[:n]); wErr != nil {
				return "", fmt.Errorf("실행 파일 압축 해제 중 오류가 발생했습니다: %w", wErr)
			}
			written += int64(n)
			if written > maxExeBytes {
				return "", fmt.Errorf("압축 해제된 실행 파일 크기가 허용 한도를 초과했습니다")
			}
			if onExtract != nil {
				onExtract(written, uncompressedSize)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("실행 파일 압축 해제 중 오류가 발생했습니다: %w", readErr)
		}
	}

	var magic [2]byte
	if _, err := outFile.ReadAt(magic[:], 0); err != nil || magic[0] != 'M' || magic[1] != 'Z' {
		return "", fmt.Errorf("압축 파일 안의 파일이 올바른 Windows 실행 파일(.exe)이 아닙니다")
	}

	if err := outFile.Sync(); err != nil {
		return "", fmt.Errorf("압축 해제 파일 디스크 기록 실패: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return "", fmt.Errorf("압축 해제 파일 닫기 실패: %w", err)
	}
	outClosed = true
	cleanupOut = false
	return outPath, nil
}

type idleBodyReader struct {
	io.Reader
	timeout time.Duration
	cancel  context.CancelFunc
}

func (r idleBodyReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(r.timeout, r.cancel)
	n, err := r.Reader.Read(p)
	if !timer.Stop() {
		return n, fmt.Errorf("다운로드 본문 수신 시간 초과: %w", context.DeadlineExceeded)
	}
	return n, err
}

func (u *Updater) idleReader(body io.Reader, cancel context.CancelFunc) idleBodyReader {
	timeout := u.BodyIdleTimeout
	if timeout <= 0 {
		timeout = defaultBodyIdleTimeout
	}
	return idleBodyReader{body, timeout, cancel}
}

func (u *Updater) verifyDigest(ctx context.Context, info *UpdateInfo, actualHex string) error {
	digest := strings.TrimSpace(info.AssetDigest)
	if expected, ok := strings.CutPrefix(strings.ToLower(digest), "sha256:"); ok {
		if !isHex64(expected) {
			return fmt.Errorf("SHA-256 해시 형식이 올바르지 않습니다")
		}
		if !strings.EqualFold(actualHex, expected) {
			return fmt.Errorf("SHA-256 무결성 검증에 실패했습니다")
		}
		return nil
	}

	checksumURL := strings.TrimSpace(info.ChecksumURL)
	if checksumURL == "" {
		return fmt.Errorf("업데이트의 SHA-256 검증 정보가 없습니다")
	}
	if err := ValidateDownloadURL(checksumURL, u.AllowInsecureForTest); err != nil {
		return err
	}

	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return fmt.Errorf("체크섬 요청 생성 실패: %w", err)
	}
	req.Header.Set("User-Agent", "EduPDF/"+NormalizeVersion(u.CurrentVersion))

	resp, err := u.downloadClient(nil).Do(req)
	if err != nil {
		return fmt.Errorf("체크섬 파일을 내려받지 못했습니다: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("체크섬 파일 서버 오류(HTTP %d)", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(u.idleReader(resp.Body, cancel), 1<<20))
	if err != nil {
		return fmt.Errorf("체크섬 파일을 읽지 못했습니다: %w", err)
	}

	expected, found := parseExpectedSHA256(string(body), info.AssetName)
	if !found {
		return fmt.Errorf("체크섬 파일에서 %s 해시를 찾지 못했습니다", info.AssetName)
	}
	if !strings.EqualFold(actualHex, expected) {
		return fmt.Errorf("SHA-256 무결성 검증에 실패했습니다")
	}
	return nil
}

func parseExpectedSHA256(content string, assetName string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var nonEmpty []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}

	for _, line := range nonEmpty {
		fields := strings.Fields(line)
		if !isHex64(fields[0]) {
			continue
		}
		if len(fields) == 1 {
			if len(nonEmpty) == 1 {
				return strings.ToLower(fields[0]), true
			}
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(line[len(fields[0]):]), "*")
		if strings.HasPrefix(name, "./") || strings.HasPrefix(name, `.\`) {
			name = name[2:]
		}
		if strings.EqualFold(name, assetName) {
			return strings.ToLower(fields[0]), true
		}
	}
	return "", false
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (u *Updater) apiClient() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{
		Timeout: 15 * time.Second,
	}
}

func (u *Updater) downloadClient(onRedirect func()) *http.Client {
	var transport http.RoundTripper
	if u.HTTPClient != nil && u.HTTPClient.Transport != nil {
		transport = u.HTTPClient.Transport
	} else if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := dt.Clone()
		cloned.ResponseHeaderTimeout = 20 * time.Second
		transport = cloned
	} else {
		transport = &http.Transport{
			ResponseHeaderTimeout: 20 * time.Second,
		}
	}

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("리다이렉트 횟수가 너무 많습니다")
			}
			if err := ValidateDownloadURL(req.URL.String(), u.AllowInsecureForTest); err != nil {
				return err
			}
			if onRedirect != nil {
				onRedirect()
			}
			return nil
		},
	}
}

// ResolveExecutablePath returns the absolute path of override, or the current running executable.
func ResolveExecutablePath(override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return filepath.Abs(override)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

// CleanupOldBinary removes leftover "<exe>.old" and ".edupdf-update-*.tmp" files next to exePath.
func CleanupOldBinary(exePath string) error {
	resolved, err := ResolveExecutablePath(exePath)
	if err != nil {
		return err
	}

	oldPath := resolved + ".old"
	var removeErr error
	if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		removeErr = err
	}

	for _, pattern := range []string{".edupdf-update-*.tmp", ".edupdf-extract-*.tmp"} {
		if matches, err := filepath.Glob(filepath.Join(filepath.Dir(resolved), pattern)); err == nil {
			for _, m := range matches {
				_ = os.Remove(m)
			}
		}
	}

	return removeErr
}

// CleanupOldBinaryWithRetry retries cleaning up "<exe>.old" while a previous instance exits.
func CleanupOldBinaryWithRetry(exePath string) {
	for i := 0; i < 6; i++ {
		if err := CleanupOldBinary(exePath); err == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
