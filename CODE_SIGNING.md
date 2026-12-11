# Code Signing & Privacy Policy

> **한국어 요약:** 에듀PDF(EduPDF)의 공식 Windows 릴리스 실행 파일(`에듀PDF.exe`)은 비영리 오픈소스 코드 서명 재단인 **SignPath Foundation**의 무료 인증서로 서명되며, 모든 PDF·이미지 처리는 외부 서버 전송 없이 사용자 PC 내에서 100% 오프라인으로 동작합니다.

---

## 1. Overview & Attribution

Free code signing provided by [SignPath.io](https://signpath.io/), certificate by [SignPath Foundation](https://signpath.org/).

This policy explains how official Windows binaries of **EduPDF (에듀PDF)** are built, signed, verified, and how user privacy is protected.

## 2. Scope of Signed Artifacts

- **Signed artifacts:** Only official tagged Windows release binaries (`에듀PDF.exe`, distributed inside `EduPDF-windows-x64.zip`) built directly from the `main` branch or `v*` release tags via the public GitHub Actions workflow [`.github/workflows/release.yml`](.github/workflows/release.yml).
- **Unsigned artifacts:** Local developer builds, pull request artifacts, and test/development builds are never signed with the SignPath Foundation certificate.

## 3. Team Roles & Governance

EduPDF is maintained as a single-maintainer open-source project on GitHub (`https://github.com/n3wr1ch/EduPDF`):

- **Author / Committer:** `n3wr1ch`
- **Reviewer / Approver:** `n3wr1ch`
- **Release & Signing Operator:** `n3wr1ch`

Security controls:

- Multi-Factor Authentication (MFA) is enforced on both the GitHub repository owner account and the SignPath account.
- External pull requests from contributors are never merged automatically and always require explicit review and approval by the maintainer (`n3wr1ch`) before entering `main` or any release tag.
- Release binaries are compiled exclusively on hosted GitHub Actions runners (`windows-latest`) from committed source code.

## 4. Privacy & Network Policy

- **100% Offline Document Processing:** All PDF merging, image conversion, and compression run strictly locally on the user's machine. Zero documents, images, filenames, metadata, analytics, or telemetry are ever uploaded or transmitted to any external server.
- **Update Check Only (Optional):** The Windows desktop application makes outbound HTTPS requests **only** to GitHub Releases (`https://api.github.com` and `https://github.com/n3wr1ch/EduPDF/releases`) when checking for or downloading a new release (`internal/updater/updater.go`). Downloaded release archives are verified against their SHA-256 checksum before applying.
- **Offline Compatibility:** If the machine is offline or network requests fail, update checks fail silently without blocking or degrading any core PDF functionality.

## 5. How Users Can Verify Signatures

After extracting `에듀PDF.exe` from `EduPDF-windows-x64.zip`, users can independently verify the digital signature:

1. **Windows Explorer:**
   - Right-click `에듀PDF.exe` → **Properties (속성)** → **Digital Signatures (디지털 서명)**
   - Confirm that the signer listed is **SignPath Foundation**.
2. **PowerShell:**
   ```powershell
   Get-AuthenticodeSignature .\에듀PDF.exe | Format-List Status, SignerCertificate
   ```
   - `Status` must be `Valid`.

## 6. Reporting Security Issues

If you discover a binary claiming to be EduPDF that is unsigned or signed by an unauthorized party, or if you suspect a security issue or unexpected network behavior, please report it immediately via [GitHub Issues](https://github.com/n3wr1ch/EduPDF/issues) or GitHub Security Advisories.
