<div align="center">
  <img src="docs/appicon.png" alt="에듀PDF 아이콘" width="112" />
  <h1>에듀PDF (EduPDF)</h1>
  <p><strong>에듀파인 일반 첨부(10MB 미만) · 품의용(5MB 미만)에 딱 맞춘 Windows 전용 PDF 병합·최적화 데스크톱 앱</strong></p>

  <p>
    <a href="https://n3wr1ch.github.io/EduPDF/">
      <img src="https://img.shields.io/badge/홈페이지-GitHub%20Pages-4f46e5?style=for-the-badge" alt="공식 홈페이지" />
    </a>
    <a href="https://github.com/n3wr1ch/EduPDF/releases/latest">
      <img src="https://img.shields.io/github/v/release/n3wr1ch/EduPDF?label=%EB%8B%A4%EC%9A%B4%EB%A1%9C%EB%93%9C&color=059669&style=for-the-badge" alt="최신 릴리스 다운로드" />
    </a>
    <img src="https://img.shields.io/badge/Go-1.26-00ADD8?style=for-the-badge&logo=go&logoColor=white" alt="Go" />
    <img src="https://img.shields.io/badge/Wails-v2.12-df0000?style=for-the-badge" alt="Wails v2" />
    <a href="LICENSE">
      <img src="https://img.shields.io/badge/License-MIT-slate?style=for-the-badge" alt="MIT License" />
    </a>
  </p>

  <p>
    <a href="https://n3wr1ch.github.io/EduPDF/"><strong>🌐 공식 홈페이지 바로가기</strong></a>
    &nbsp;·&nbsp;
    <a href="https://github.com/n3wr1ch/EduPDF/releases/latest/download/EduPDF-windows-x64.zip"><strong>⬇️ Windows 최신 버전 다운로드 (ZIP 압축 해제 후 실행)</strong></a>
  </p>
</div>

---

## 주요 특징

- **에듀파인 10MB · 품의용 5MB 원클릭 최적화**: **일반 첨부(9.5 MiB 이하)** 와 **품의용(4.75 MiB 이하)** 중 선택해 자동 단계별 최적화 수행
- **하나로 병합 · 개별 파일 총합 맞춤**: 여러 PDF와 이미지를 순서대로 하나의 PDF로 합치는 기본 모드와, 각 파일명을 유지한 채 전체 총합을 10MB·5MB 미만으로 자동 배분해 저장하는 **개별 유지** 모드를 모두 지원 (Windows는 충돌 방지 하위 폴더 저장, 웹은 UTF-8 ZIP 일괄 다운로드 및 개별 저장 지원)
- **한글(HWP) PDF 사진 가로줄 방지**:
  - HWP PDF 특유의 `/Type /XObject` 생략 이미지(`/Subtype /Image` 단독 객체) 및 `[ /FlateDecode /DCTDecode ]` 이중 필터 직접 디코딩 지원
  - `/Interpolate` 제거 및 분할 스트립 전용 무링잉(`BiLinear` + `Src`) 스케일링 적용
  - 1차 무리사이즈 고화질(Q85) 우선 처리 후 초과 시에만 200 → 150 → 120 → 95 → 75 DPI로 점진 압축
- **100% 오프라인 로컬 처리**: 공문·학생 사진이 외부 서버로 전송되지 않는 안전한 로컬 실행
- **PDF · 이미지 드래그 앤 드롭 & 혼합 병합**: 창 아무 곳에나 여러 PDF와 이미지(`JPG`, `PNG`, `WebP`, `BMP`, `TIFF`, `GIF`)를 끌어다 놓고 순서를 바꾼 뒤 한 번에 병합·압축 (스마트폰 EXIF 자동 회전 + A4 맞춤 지원)
- **2차 WebView `pdf.js` 래스터 폴백**: 특수 인코딩 문서로 1차 순수 Go 압축 후에도 9.5 MB를 초과하면 자동으로 고강도 정밀 변환 수행
- **자동 업데이트 지원**: GitHub Releases 기반 자동 버전 확인, SHA-256 무결성 검증, 원클릭 실행 파일 교체 및 자동 재시작 지원 (오프라인 환경에서는 방해 없이 무시)
- **외부 의존성 제로**: Ghostscript나 Python 설치 없이 약 18.6 MB 단일 `.exe` 파일로 바로 실행

---

## 검증된 압축 성능 예시

- **실제 HWP 내보내기 PDF (10페이지, 이미지 830개, 이중 필터 포함)**:
  `63.34 MiB` → **`7.30 MiB`** (순수 Go 엔진 2단계 200 DPI / Q82 완료, 텍스트·원본 이미지 객체 830개 모두 보존)

---

## 프로젝트 구조

```text
EduPDF/
├─ .github/workflows/release.yml # 태그 푸시 시 자동 테스트·빌드·ZIP·GitHub Release 배포
├─ CHANGELOG.md                  # 버전별 사용자용 업데이트 내역 (릴리스 노트 자동 연동)
├─ CODE_SIGNING.md               # 오픈소스 코드 서명(SignPath Foundation) 및 개인정보 처리 정책
├─ main.go                       # Wails v2 앱 진입점, 버전 주입 & /api/pdf/ AssetServer 핸들러
├─ app.go                        # 파일 선택·드롭 검사·미리보기·압축·폴더 열기 바인딩
├─ app_update.go                 # 자동 업데이트 확인·적용·재시작 Wails 바인딩
├─ wails.json                    # Wails 빌드 및 앱 버전(info.productVersion)·메타데이터
├─ internal/
│  ├─ pdfcomp/
│  │  ├─ compress.go             # 순수 Go pdfcpu 병합·이미지 재압축·10MB 자동 맞춤 엔진
│  │  ├─ images.go               # 이미지→A4 PDF 변환·EXIF 자동 회전·알파 평탄화
│  │  └─ compress_test.go        # 대용량 스캔/스트립/이중필터 단위 테스트
│  └─ updater/
│     ├─ version.go              # SemVer 버전 파싱 및 비교
│     ├─ updater.go              # GitHub Releases 확인·HTTPS 다운로드·SHA-256 검증·EXE 교체
│     └─ updater_test.go         # 업데이터 단위 테스트
├─ frontend/                     # React 19 + TypeScript + Tailwind + shadcn/ui + pdfjs-dist
├─ docs/                         # GitHub Pages 정적 홈페이지
└─ build/                        # 앱 아이콘 리소스 (appicon.png, windows/icon.ico)
```

---

## 직접 빌드 및 테스트

### 사전 요구사항
- Go 1.24+
- Node.js 20+
- [Wails CLI v2](https://wails.io/docs/gettingstarted/installation) (`go install github.com/wailsapp/wails/v2/cmd/wails@v2.12.0`)

### 테스트 실행
```bash
go test -count=1 -v ./...
```

### Windows 단일 실행파일 빌드
> `wails.json`의 `info.productVersion`이 앱 버전 및 자동 업데이트 기준 버전으로 사용됩니다.

```bash
wails build -clean
# 생성 위치: build/bin/에듀PDF.exe

# GitHub Releases 배포용 ZIP 패키징
Compress-Archive -Path build\bin\에듀PDF.exe -DestinationPath build\bin\EduPDF-windows-x64.zip -Force
```

### 자동 릴리스 (GitHub Actions)
- [CHANGELOG.md](CHANGELOG.md)에 새 버전(`## vX.Y.Z`) 업데이트 내역을 적은 뒤 `v*` 태그를 푸시하면(`.github/workflows/release.yml`), GitHub 서버에서 테스트·Windows 빌드·`EduPDF-windows-x64.zip` 압축·사용자용 릴리스 노트까지 자동으로 게시됩니다.
```bash
git tag v1.3.0
git push origin main --tags
```
- 또는 GitHub 저장소 **Actions → Release → Run workflow** 버튼으로도 새 버전 릴리스를 바로 생성할 수 있습니다.

---

## 코드 서명 및 개인정보 처리 안내

- **오픈소스 코드 서명:** Free code signing provided by SignPath.io, certificate by SignPath Foundation. 공식 Windows 릴리스(`에듀PDF.exe`)는 GitHub Actions([`.github/workflows/release.yml`](.github/workflows/release.yml))를 통해 빌드 및 서명됩니다.
- **100% 오프라인 처리 및 무텔레메트리:** 모든 PDF·이미지 병합 및 압축은 사용자 PC 내부에서만 처리되며, 문서·사진·사용 통계는 외부 서버로 전송되지 않습니다. 네트워크 접속은 자동 업데이트 확인 시 GitHub Releases 조회 용도로만 사용됩니다.
- 상세 정책, 1인 메인테이너 거버넌스, 디지털 서명 확인 방법은 [CODE_SIGNING.md](CODE_SIGNING.md)에서 확인할 수 있습니다.

---

## 라이선스

[MIT License](LICENSE)
