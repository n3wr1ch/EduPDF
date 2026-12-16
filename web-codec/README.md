# 에듀PDF 웹 사진 처리

브라우저에서 PDF 구조, 첨부 용량 판정과 최종 PDF 검증은 Go가 담당한다. 지원되는 JPEG는 압축된 상태로 워커에 보내고, 워커 안에서 Rust의 zune-jpeg 디코더, C++의 SIMD Catmull-Rom 축소 필터, 기존 JPEGli 인코더를 순서대로 사용한다. 픽셀 배열은 워커 밖으로 보내지 않는다. 웹용 코덱은 Vite가 웹 번들에 넣는다. Windows 데스크톱 빌드에는 넣지 않는다.

[압축 속도와 화질 검증 결과](BENCHMARK.md)

## 처리 조건

- 직접 지정한 8비트 DeviceRGB, 단일 DCT, 일반적인 4:2:0 또는 4:4:4 베이스라인 JPEG가 대상이다. 마스크, 반전, ColorTransform 0, 특수 색상, 분할 띠, 프로그레시브 JPEG는 Go가 처리한다.
- 한 이미지의 긴 변은 최대 8,192픽셀, 전체는 최대 1,000만 픽셀, JPEG 스트림은 최대 4 MiB다. 모바일 또는 메모리가 적은 기기에서는 400만 픽셀을 넘으면 기존 처리로 돌아간다.
- MRC나 G4 대상이 될 수 있는 고해상도 문서에서는 강한 색이 넓게 분포하는 사진만 가속한다. 나머지는 기존 직인, 음영과 망점 보호 처리를 거친다. 모든 픽셀에서 R·G·B가 같고 출력 폭이 8의 배수일 때만 워커가 단일 회색 채널을 쓴다.
- 각 워커는 한 번의 압축 동안 같은 SHA-256, 원본 치수와 분류 조건을 가진 최근 이미지 하나를 재사용한다. 큰 사진의 작업 공간도 해당 문서 안에서 재사용하고, 압축이 끝나면 디코더와 인코더를 해제한다. 워커 수와 동시 작업량은 기기에 맞춰 제한한다. 이 제한은 브라우저 전체 메모리 상한을 뜻하지 않는다.
- 비슷한 크기의 사진 문서에서는 여섯 표본을 사용하고, 첫 두 단계의 실제 해상도가 같으면 용량 변화로 다음 품질을 예측한다. 최종 파일의 용량을 측정하고 초과하면 기존 보정 절차로 이어진다.
- 미리보기의 최종 PDF가 목표를 충족할 때만 다음 저장에 한 번 재사용한다. 파일별 고유 ID, 순서, 요청 모드가 모두 같아야 한다. 입력 삭제나 취소 시 보관을 해제한다.

## 코덱 갱신

일반 웹 빌드는 저장소의 `frontend/src/lib/web/photo.wasm`을 사용한다. 코덱 소스를 바꿀 때만 Rust 2024 에디션을 지원하는 Cargo, wasm32 대상, WebAssembly를 지원하는 clang++가 필요하다. 저장소 루트에서 실행한다.

```sh
rustup target add wasm32-unknown-unknown
cargo test --locked --manifest-path web-codec/Cargo.toml
scripts/build-photo-codec.sh
```

이후 기존 `scripts/build-web.ps1`로 Go 엔진과 웹 번들을 갱신한다. 웹 엔진을 이미 빌드했다면 프런트엔드만 갱신할 때 `npm --prefix frontend run build:web`을 쓸 수 있다.

```sh
node --test frontend/tests/*.test.cjs
GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/pdfcomp -run 'TestWeb|TestWasm|TestSelectSampleDecodedCache|TestStratifiedSampleFoldsDuplicateLogos'
go test ./...
```

zune-core와 zune-jpeg의 MIT 라이선스는 [서드파티 고지](../docs/THIRD_PARTY_NOTICES.txt)에 포함한다.
