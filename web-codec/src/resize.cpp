// Separable, anti-aliased Catmull-Rom or bilinear. The Rust caller supplies normalized
// plans and a ring buffer. Each SIMD lane accumulates one RGBA channel.
using Byte = unsigned char;
using Pixel = Byte __attribute__((ext_vector_type(4), aligned(1)));
using Color = float __attribute__((ext_vector_type(4), aligned(4)));
struct Tap { unsigned index; float weight; };

extern "C" void resize_rgba(const Pixel *src, Pixel *dst, unsigned w, unsigned nw, unsigned nh,
                            const unsigned *xs, const Tap *xt, const unsigned *ys, const Tap *yt,
                            Color *ring, unsigned rows) {
    unsigned next = 0;
    for (unsigned y = 0; y < nh; ++y) {
        while (next <= yt[ys[y+1]-1].index) {
            const Pixel *in = src + next*w;
            Color *out = ring + (next % rows)*nw;
            for (unsigned x = 0; x < nw; ++x) {
                Color sum = {};
                for (unsigned i = xs[x]; i < xs[x+1]; ++i)
                    sum += __builtin_convertvector(in[xt[i].index], Color) * xt[i].weight;
                out[x] = sum;
            }
            ++next;
        }
        for (unsigned x = 0; x < nw; ++x) {
            Color sum = {};
            for (unsigned j = ys[y]; j < ys[y+1]; ++j)
                sum += ring[(yt[j].index % rows)*nw+x] * yt[j].weight;
            sum = __builtin_elementwise_min(__builtin_elementwise_max(sum, (Color)0.f), (Color)255.f);
            sum[3] = 255.f;
            dst[y*nw+x] = __builtin_convertvector(sum + .5f, Pixel);
        }
    }
}
