# 에듀PDF 웹 사진 처리

브라우저에서 PDF 구조, 첨부 용량 판정과 최종 PDF 검증은 Go가 담당한다. 지원되는 JPEG는 압축된 상태로 워커에 보내고, 워커 안에서 Rust의 zune-jpeg 디코더, C++의 SIMD 축소 필터, 기존 JPEGli 인코더를 순서대로 사용한다. 픽셀 배열은 워커 밖으로 보내지 않는다. 웹용 코덱은 Vite가 웹 번들에 넣는다. Windows 데스크톱 빌드에는 넣지 않는다.

[압축 속도와 화질 검증 결과](BENCHMARK.md)

## 처리 조건

- 직접 지정한 8비트 DeviceRGB, 단일 DCT, 일반적인 4:2:0 또는 4:4:4 베이스라인 JPEG가 대상이다. 마스크, 반전, ColorTransform 0, 특수 색상, 프로그레시브 JPEG는 Go가 처리한다. 아래 조건에 맞는 띠 조각에는 별도 한도를 적용한다.
- 일반 사진은 Catmull-Rom 필터로 축소한다. 긴 변은 최대 8,192픽셀, 전체는 최대 1,000만 픽셀, JPEG 스트림은 최대 4 MiB다. 모바일 또는 메모리가 적은 기기에서는 400만 픽셀을 넘으면 기존 처리로 돌아간다.
- MRC나 G4 대상이 될 수 있는 고해상도 문서에서는 강한 색이 넓게 분포하는 사진만 가속한다. 나머지는 기존 직인, 음영과 망점 보호 처리를 거친다. 모든 픽셀에서 R·G·B가 같고 출력 폭이 8의 배수일 때만 워커가 단일 회색 채널을 쓴다.
- 각 워커는 한 번의 압축 동안 같은 SHA-256, 원본 치수와 분류 조건을 가진 최근 이미지 하나를 재사용한다. 큰 사진의 작업 공간도 해당 문서 안에서 재사용하고, 압축이 끝나면 디코더와 인코더를 해제한다. 워커 수와 동시 작업량은 기기에 맞춰 제한한다. 이 제한은 브라우저 전체 메모리 상한을 뜻하지 않는다.
- 비슷한 크기의 사진 문서에서는 여섯 표본을 사용하고, 첫 두 단계의 실제 해상도가 같으면 용량 변화로 다음 품질을 예측한다. 최종 파일의 용량을 측정하고 초과하면 기존 보정 절차로 이어진다.
- 미리보기의 최종 PDF가 목표를 충족할 때만 다음 저장에 한 번 재사용한다. 파일별 고유 ID, 순서, 요청 모드가 모두 같아야 한다. 입력 삭제나 취소 시 보관을 해제한다.

## 한글·Office가 가로 또는 세로로 분할한 사진

- 병합을 마치면 이미지 확인과 사진 조각 분석을 별도 단계로 알린다. 일반·품의 모드에서 중복된 띠 JPEG를 정리하면 목표에 들어올 것으로 예상될 때는 원본 이미지 그대로 PDF를 먼저 작성해 실제 크기를 확인한다.
- 같은 쪽에서 방향이 같고 긴 변이 묶음 최댓값의 70% 이상인 조각끼리 축소 비율을 맞춘다. 처리 가능한 RGB 조각이 8개 이상이고 그중 JPEG가 있는 묶음은 색상 유지와 문서용 품질 보정(+6)을 함께 적용한다. 희미한 직인이 있는 한 조각을 놓치지 않도록 일부 표본만으로 회색 변환을 결정하지 않는다. 섞여 있는 무손실 RGB 조각은 Go에서 같은 설정을 쓴다.
- 워커가 처리하는 조각은 짧은 변 360픽셀 이하, 긴 변이 짧은 변의 3배 이상이면서 최대 32,768픽셀, 총 200만 픽셀 이하로 제한한다. 한 개의 Adobe APP14가 YCbCr을 명시한 JPEG도 허용한다. 추가 파라미터 없는 Flate와 DCT 조합은 Go에서 바깥 압축을 풀고 JPEG를 검사한다. 풀기 전후 모두 4 MiB 이하여야 한다.
- 워커는 묶음에서 정한 품질을 유지하고 축소 시 양선형 필터를 쓴다. 워커 오류, 형식 불일치, 잘못된 결과 치수나 색상은 해당 조각을 Go에서 다시 처리한다.
- 중복을 제외한 이미지 작업이 128개 이상이고 절반 이상이 워커로 보낼 수 있는 색상 조각이면, 150 DPI에서 예상되는 픽셀 수로 나눈 뒤 각 구간에서 원본 바이트 크기에 따라 표본을 뽑는다. 비슷한 용량의 조각이라도 축소 후 면적이 다를 수 있기 때문이다. 보정 여부는 완성한 PDF의 바이트 수로 결정한다.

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
GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/pdfcomp -run 'TestWeb|TestWasm|TestSelectSampleDecodedCache|TestStratifiedSampleFoldsDuplicateLogos|TestHWP.*Strip|TestCompressHorizontalStripsNoSeams|TestSquareBEMergeFilesAndMergeBytesBothOrders|TestSamplePlanByteMassMedianHandlesSizeCliff'
go test ./...
```

zune-core와 zune-jpeg의 MIT 라이선스는 [서드파티 고지](../docs/THIRD_PARTY_NOTICES.txt)에 포함한다.
