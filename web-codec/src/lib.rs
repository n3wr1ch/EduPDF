// One decoder per browser JPEG worker. Only opaque baseline YCbCr JPEGs
// preflighted by pdfcomp enter here. Zero pointers mean "use the Go path".
use std::cell::RefCell;
use zune_core::{bytestream::ZCursor, colorspace::ColorSpace, options::DecoderOptions};
use zune_jpeg::JpegDecoder;

const MAX_SIDE: usize = 8192;
const MAX_PIXELS: usize = 10_000_000;
const MAX_BYTES: usize = 4 << 20;

#[derive(Default)]
struct Photo {
    jpeg: Vec<u8>,
    pixels: Vec<u8>,
    scaled: Vec<u8>,
    neutral: bool,
    strip: bool,
    width: usize,
    height: usize,
}

thread_local! {
    static PHOTO: RefCell<Photo> = RefCell::default();
}

// The host writes only the returned input slice, before the next call.
#[unsafe(no_mangle)]
pub extern "C" fn input(len: usize) -> *mut u8 {
    PHOTO.with_borrow_mut(|photo| {
        photo.width = 0;
        if !(1..=MAX_BYTES).contains(&len) {
            return std::ptr::null_mut();
        }
        photo.jpeg.resize(len, 0);
        photo.jpeg.as_mut_ptr()
    })
}

// Return the same content-based quality adjustment as content_weight.go.
// Never discard isolated color marks. Only perfectly neutral pixels may use a single plane.
const FALLBACK: i32 = -100;

#[unsafe(no_mangle)]
pub extern "C" fn decode(w: usize, h: usize, require_photo: bool, strip: bool) -> i32 {
    PHOTO.with_borrow_mut(|photo| {
        photo.width = 0;
        let (side, pixels) = if strip {
            (32768, 2_000_000)
        } else {
            (MAX_SIDE, MAX_PIXELS)
        };
        if !(2..=side).contains(&w)
            || !(2..=side).contains(&h)
            || w * h > pixels
            || (strip && (w.min(h) > 360 || w.max(h) < 3 * w.min(h)))
        {
            return FALLBACK;
        }
        let options = DecoderOptions::default()
            .set_strict_mode(true)
            .set_max_width(w)
            .set_max_height(h)
            .jpeg_set_max_scans(1)
            .jpeg_set_out_colorspace(ColorSpace::RGBA);
        let mut decoder = JpegDecoder::new_with_options(ZCursor::new(&photo.jpeg), options);
        if decoder.decode_headers().is_err()
            || decoder.dimensions() != Some((w, h))
            || decoder.input_colorspace() != Some(ColorSpace::YCbCr)
            || decoder.output_buffer_size() != Some(w * h * 4)
        {
            return FALLBACK;
        }
        photo.pixels.resize(w * h * 4, 0);
        if decoder.decode_into(&mut photo.pixels).is_err() {
            return FALLBACK;
        }
        // For potential MRC pages require substantially more than its 12%
        // protected-color ceiling, even at a higher chroma threshold. Never
        // handle grayscale, paper or sparse ink as high-resolution photos.
        if require_photo && !color_photo(&photo.pixels) {
            return FALLBACK;
        }
        // Go already chose a shared quality and color model for the group.
        photo.strip = strip;
        photo.neutral = !strip
            && photo
                .pixels
                .chunks_exact(4)
                .all(|p| p[0] == p[1] && p[1] == p[2]);
        photo.width = w;
        photo.height = h;
        if strip {
            0
        } else {
            quality_offset(&photo.pixels, w, h)
        }
    })
}

#[inline]
fn chroma(p: &[u8]) -> u8 {
    p[0].max(p[1]).max(p[2]) - p[0].min(p[1]).min(p[2])
}

#[unsafe(no_mangle)]
pub extern "C" fn neutral() -> bool {
    PHOTO.with_borrow(|photo| photo.width > 0 && photo.neutral)
}

fn color_photo(pixels: &[u8]) -> bool {
    let required = (pixels.len() / 4) * 15 / 100;
    pixels
        .chunks_exact(4)
        .filter(|p| chroma(p) > 34)
        .nth(required)
        .is_some()
}

fn quality_offset(pixels: &[u8], w: usize, h: usize) -> i32 {
    let luma = |p: &[u8]| (299 * p[0] as i32 + 587 * p[1] as i32 + 114 * p[2] as i32 + 500) / 1000;
    let (mut edges, mut paper, mut saturated, mut total) = (0, 0, 0, 0);
    for y in (0..h).step_by((h / 128).max(1)) {
        for x in (0..w).step_by((w / 128).max(1)) {
            let p = &pixels[(y * w + x) * 4..];
            let l = luma(p);
            let dx = if x + 1 < w {
                (l - luma(&p[4..])).abs()
            } else {
                0
            };
            let dy = if y + 1 < h {
                (l - luma(&p[w * 4..])).abs()
            } else {
                0
            };
            edges += i32::from(dx + dy >= 48);
            paper += i32::from(l >= 220 && chroma(p) <= 22);
            saturated += i32::from(chroma(p) >= 45);
            total += 1;
        }
    }
    if edges * 100 >= total * 4 && paper * 100 >= total * 35 {
        6
    } else if edges * 100 >= total * 12 && saturated * 100 < total * 35 {
        4
    } else if paper * 100 < total * 8 && edges * 100 < total * 6 {
        -4
    } else {
        0
    }
}

#[repr(C)]
struct Tap {
    index: u32,
    weight: f32,
}

struct Axis {
    offsets: Vec<u32>,
    taps: Vec<Tap>,
    rows: usize,
}

// Widen the filter for strong reductions just like buildResamplePlan.
// A four-point interpolation without widening would alias fine text.
fn plan(src: usize, dst: usize, strip: bool) -> Axis {
    let scale = src as f64 / dst as f64;
    let support = if strip { 1. } else { 2. };
    let mut offsets = Vec::with_capacity(dst + 1);
    let mut taps = Vec::with_capacity(2 * support as usize * src + dst);
    let mut rows = 1;
    offsets.push(0);
    for i in 0..dst {
        let center = (i as f64 + 0.5) * scale - 0.5;
        let start = (center - support * scale).floor() as usize;
        let end = src.min((center + support * scale).ceil() as usize);
        rows = rows.max(end - start);
        let first = taps.len();
        let mut total = 0.;
        for x in start..end {
            let t = ((center - x as f64) * (1. / scale)).abs();
            if t >= support {
                continue;
            }
            let weight = if strip {
                1. - t
            } else if t < 1. {
                ((1.5 * t) - 2.5) * t * t + 1.
            } else {
                ((-0.5 * t + 2.5) * t - 4.) * t + 2.
            };
            if weight != 0. {
                total += weight;
                taps.push(Tap {
                    index: x as u32,
                    weight: weight as f32,
                });
            }
        }
        assert!(first < taps.len() && total > 0.);
        for tap in &mut taps[first..] {
            tap.weight = (tap.weight as f64 * (1. / total)) as f32;
        }
        offsets.push(taps.len() as u32);
    }
    Axis {
        offsets,
        taps,
        rows,
    }
}

unsafe extern "C" {
    fn resize_rgba(
        src: *const u8,
        dst: *mut u8,
        w: u32,
        nw: u32,
        nh: u32,
        xs: *const u32,
        xt: *const Tap,
        ys: *const u32,
        yt: *const Tap,
        ring: *mut f32,
        rows: u32,
    );
}

#[unsafe(no_mangle)]
pub extern "C" fn pixels(nw: usize, nh: usize) -> *const u8 {
    PHOTO.with_borrow_mut(|photo| {
        let (w, h) = (photo.width, photo.height);
        if nw == 0 || nh == 0 || nw > w || nh > h {
            return std::ptr::null();
        }
        if (nw, nh) == (w, h) {
            return photo.pixels.as_ptr();
        }
        let x = plan(w, nw, photo.strip);
        let y = plan(h, nh, photo.strip);
        if y.rows * nw > 512 * 1024 {
            return std::ptr::null();
        }
        let mut ring = vec![0f32; 4 * nw * y.rows];
        photo.scaled.resize(4 * nw * nh, 0);
        // SAFETY: plans contain only in-bounds indices for their source
        // axis. The destination and row storage are disjoint owned vectors.
        unsafe {
            resize_rgba(
                photo.pixels.as_ptr(),
                photo.scaled.as_mut_ptr(),
                w as u32,
                nw as u32,
                nh as u32,
                x.offsets.as_ptr(),
                x.taps.as_ptr(),
                y.offsets.as_ptr(),
                y.taps.as_ptr(),
                ring.as_mut_ptr(),
                y.rows as u32,
            );
        }
        photo.scaled.as_ptr()
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strips_use_widened_bilinear_weights_at_edges_and_interior() {
        let axis = plan(12, 3, true);
        let weights = |i: usize| &axis.taps[axis.offsets[i] as usize..axis.offsets[i + 1] as usize];
        for i in 0..3 {
            let taps = weights(i);
            assert!(taps.iter().all(|t| t.index < 12 && t.weight > 0.));
            assert!((taps.iter().map(|t| t.weight).sum::<f32>() - 1.).abs() < 1e-6);
        }
        let center = weights(1);
        assert_eq!(center.len(), 8);
        assert_eq!((center[0].index, center[7].index), (2, 9));
        assert_eq!(center[0].weight, 1. / 32.);
        assert_eq!(center[3].weight, 7. / 32.);
    }

    #[test]
    fn protect_paper_and_small_color_marks() {
        let mut page = [255u8; 400];
        for i in 0..15 {
            page[i * 4 + 2] = 0;
        }
        assert!(!color_photo(&page));
        page[15 * 4 + 2] = 200;
        assert!(color_photo(&page));
    }

    #[test]
    fn downsample_filters_the_entire_source_footprint() {
        let (w, h) = (512usize, 257usize);
        let src: Vec<u8> = (0..w * h)
            .flat_map(|i| {
                let red = if i % 2 == 0 { 255 } else { 0 };
                [red, 255 - red, 60, 255]
            })
            .collect();
        PHOTO.with_borrow_mut(|p| {
            p.width = w;
            p.height = h;
            p.pixels = src;
        });
        for (nw, nh) in [(32, 17), (5, 2), (1, 1)] {
            assert!(!pixels(nw, nh).is_null());
            PHOTO.with_borrow(|p| {
                for pixel in p.scaled.chunks_exact(4) {
                    assert!(pixel[0].abs_diff(128) < 5 && pixel[1].abs_diff(128) < 5);
                    assert_eq!(&pixel[2..], &[60, 255]);
                }
            });
        }
        assert!(pixels(w + 1, h).is_null());
        assert!(pixels(1, 0).is_null());
    }
}
