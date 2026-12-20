/* yomgui_accel.c provides native C99 hot-path kernels for the embedded Yomgui
   ecosystem inside QuickJS script runtimes (run_code / --js / PTC):
     - Talisman: Levenshtein (unlimited & banded), Damerau-Levenshtein OSA
       (unlimited & banded), Jaro, Jaro-Winkler, Hamming (+ bitwise popcount),
       LCS (linear DC3 + Kasai), Dice bigram coefficient, SIFT4 (standard &
       transpositions), vector distances (Euclidean/Squared/Manhattan/
       Chebyshev/Canberra/Minkowski/Cosine), UTF-8 CRC32, ASCII Soundex/Refined.
     - Graphology: ForceAtlas2 (standard & Barnes-Hut quadtree), Force layout,
       Noverlap spatial-grid collision removal, PageRank, Brandes betweenness
       (unweighted BFS & weighted Dijkstra), Closeness centrality, HITS,
       Eigenvector centrality.
     - Pandemonium: per-runtime xoshiro256** PRNG, in-place TypedArray Fisher-
       Yates shuffle, weighted CDF upperBound binary search, batch random typed
       ints/floats.
     - Obliterator: fast C99 range materialization and TypedArray take slices.

   Invariants:
   - Strictly C99, zero global mutable state, 100% thread-safe & re-entrant.
   - Coerce ALL JS arguments (scalars, object properties, strings) BEFORE
     extracting any raw TypedArray pointer so user getters/valueOf() cannot
     detach ArrayBuffers underneath a raw pointer.
   - Never leave a pending QuickJS exception when returning a normal JSValue.
   - Bound every loop against malformed CSR indices, NaN/Inf coords, and cycles. */

#include "yomgui_accel.h"
#include "shim.h"

#include <float.h>
#include <math.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

/* =========================================================================
   1. Portable bit ops, TypedArray view helpers & per-runtime xoshiro256**
   ========================================================================= */

static inline uint32_t yg_popcnt32(uint32_t x)
{
#if defined(__GNUC__) || defined(__clang__)
    return (uint32_t)__builtin_popcount(x);
#else
    x = x - ((x >> 1) & 0x55555555u);
    x = (x & 0x33333333u) + ((x >> 2) & 0x33333333u);
    return (((x + (x >> 4)) & 0x0f0f0f0fu) * 0x01010101u) >> 24;
#endif
}

typedef struct {
    int type;
    uint8_t *ptr;
    size_t len;
    size_t bpe;
} YgTypedView;

static int yg_get_typed_view(JSContext *ctx, JSValueConst val, YgTypedView *out)
{
    int ta_type = JS_GetTypedArrayType(val);
    size_t byte_offset = 0, byte_length = 0, bpe = 0, ab_size = 0;
    JSValue ab;
    uint8_t *raw;

    if (ta_type < 0)
        return 0;
    if (ta_type == JS_TYPED_ARRAY_BIG_INT64 ||
        ta_type == JS_TYPED_ARRAY_BIG_UINT64 ||
        ta_type == JS_TYPED_ARRAY_FLOAT16)
        return 0;

    ab = JS_GetTypedArrayBuffer(ctx, val, &byte_offset, &byte_length, &bpe);
    if (JS_IsException(ab)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    raw = JS_GetArrayBuffer(ctx, &ab_size, ab);
    if (!raw && JS_HasException(ctx))
        JS_FreeValue(ctx, JS_GetException(ctx));
    JS_FreeValue(ctx, ab);
    if (!raw || bpe == 0 || byte_offset > ab_size || byte_length > ab_size - byte_offset)
        return 0;

    out->type = ta_type;
    out->ptr = raw + byte_offset;
    out->len = byte_length / bpe;
    out->bpe = bpe;
    return 1;
}

static inline int yg_views_overlap(const YgTypedView *a, const YgTypedView *b)
{
    uintptr_t a_start, a_end, b_start, b_end;
    if (a->len == 0 || b->len == 0)
        return 0;
    a_start = (uintptr_t)a->ptr;
    a_end = a_start + a->len * a->bpe;
    b_start = (uintptr_t)b->ptr;
    b_end = b_start + b->len * b->bpe;
    return a_start < b_end && b_start < a_end;
}

static inline uint32_t yg_f64_to_u32_ecma(double val)
{
    double t;
    if (!isfinite(val) || val == 0.0)
        return 0u;
    t = fmod(trunc(val), 4294967296.0);
    if (t < 0.0)
        t += 4294967296.0;
    return (uint32_t)t;
}

static inline int yg_is_pointer_typed_view(const YgTypedView *v)
{
    return v->type == JS_TYPED_ARRAY_UINT8 ||
           v->type == JS_TYPED_ARRAY_UINT16 ||
           v->type == JS_TYPED_ARRAY_UINT32 ||
           v->type == JS_TYPED_ARRAY_INT32;
}

static inline double yg_tv_get_f64(const YgTypedView *v, size_t i)
{
    switch (v->type) {
    case JS_TYPED_ARRAY_FLOAT64:
        return ((const double *)v->ptr)[i];
    case JS_TYPED_ARRAY_FLOAT32:
        return (double)((const float *)v->ptr)[i];
    case JS_TYPED_ARRAY_INT32:
        return (double)((const int32_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_UINT32:
        return (double)((const uint32_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_INT16:
        return (double)((const int16_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_UINT16:
        return (double)((const uint16_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_INT8:
        return (double)((const int8_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_UINT8:
    case JS_TYPED_ARRAY_UINT8C:
        return (double)v->ptr[i];
    default:
        return 0.0;
    }
}

static inline void yg_tv_set_f64(const YgTypedView *v, size_t i, double val)
{
    switch (v->type) {
    case JS_TYPED_ARRAY_FLOAT64:
        ((double *)v->ptr)[i] = val;
        break;
    case JS_TYPED_ARRAY_FLOAT32:
        ((float *)v->ptr)[i] = (float)val;
        break;
    case JS_TYPED_ARRAY_INT32:
        ((int32_t *)v->ptr)[i] = (int32_t)yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT32:
        ((uint32_t *)v->ptr)[i] = yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_INT16:
        ((int16_t *)v->ptr)[i] = (int16_t)(uint16_t)yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT16:
        ((uint16_t *)v->ptr)[i] = (uint16_t)yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_INT8:
        ((int8_t *)v->ptr)[i] = (int8_t)(uint8_t)yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT8:
        v->ptr[i] = (uint8_t)yg_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT8C:
        if (val <= 0.0 || isnan(val))
            v->ptr[i] = 0;
        else if (val >= 255.0)
            v->ptr[i] = 255;
        else
            v->ptr[i] = (uint8_t)lrint(val);
        break;
    default:
        break;
    }
}

static inline uint32_t yg_tv_get_u32(const YgTypedView *v, size_t i)
{
    switch (v->type) {
    case JS_TYPED_ARRAY_UINT32:
        return ((const uint32_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_UINT16:
        return (uint32_t)((const uint16_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_UINT8:
    case JS_TYPED_ARRAY_UINT8C:
        return (uint32_t)v->ptr[i];
    case JS_TYPED_ARRAY_INT32:
        return (uint32_t)((const int32_t *)v->ptr)[i];
    default:
        return 0;
    }
}

/* SplitMix64 + xoshiro256** per-runtime PRNG (stored inside a private GC'd ArrayBuffer) */
static uint64_t yg_splitmix64(uint64_t *x)
{
    uint64_t z = (*x += 0x9e3779b97f4a7c15ULL);
    z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9ULL;
    z = (z ^ (z >> 27)) * 0x94d049bb133111ebULL;
    return z ^ (z >> 31);
}

static inline uint64_t yg_rotl64(uint64_t x, int k)
{
    return (x << k) | (x >> (64 - k));
}

static uint64_t yg_xoshiro_next(uint64_t s[4])
{
    const uint64_t result = yg_rotl64(s[1] * 5ULL, 7) * 9ULL;
    const uint64_t t = s[1] << 17;
    s[2] ^= s[0];
    s[3] ^= s[1];
    s[1] ^= s[2];
    s[0] ^= s[3];
    s[2] ^= t;
    s[3] = yg_rotl64(s[3], 45);
    return result;
}

static inline double yg_xoshiro_f64(uint64_t s[4])
{
    return (double)(yg_xoshiro_next(s) >> 11) * (1.0 / 9007199254740992.0);
}

/* Unbiased uniform uint64 in [0, bound - 1] */
static uint64_t yg_xoshiro_bounded(uint64_t s[4], uint64_t bound)
{
    uint64_t threshold;
    if (bound <= 1)
        return 0;
    threshold = (0ULL - bound) % bound;
    for (;;) {
        uint64_t r = yg_xoshiro_next(s);
        if (r >= threshold)
            return r % bound;
    }
}

static uint64_t *yg_get_rng_state(JSContext *ctx, JSValueConst data_val)
{
    size_t sz = 0;
    uint8_t *p = JS_GetArrayBuffer(ctx, &sz, data_val);
    if (!p && JS_HasException(ctx))
        JS_FreeValue(ctx, JS_GetException(ctx));
    if (!p || sz < 4 * sizeof(uint64_t))
        return NULL;
    return (uint64_t *)p;
}

static int yg_get_prop_bool(JSContext *ctx, JSValueConst obj, const char *key, int def_val, int *out)
{
    JSValue v = JS_GetPropertyStr(ctx, obj, key);
    if (JS_IsException(v))
        return -1;
    if (JS_IsUndefined(v)) {
        *out = def_val;
    } else {
        int b = JS_ToBool(ctx, v);
        JS_FreeValue(ctx, v);
        if (b < 0)
            return -1;
        *out = b;
        return 0;
    }
    JS_FreeValue(ctx, v);
    return 0;
}

static int yg_get_prop_f64(JSContext *ctx, JSValueConst obj, const char *key, double def_val, double *out)
{
    JSValue v = JS_GetPropertyStr(ctx, obj, key);
    if (JS_IsException(v))
        return -1;
    if (JS_IsUndefined(v)) {
        *out = def_val;
        JS_FreeValue(ctx, v);
        return 0;
    }
    if (JS_ToFloat64(ctx, out, v)) {
        JS_FreeValue(ctx, v);
        return -1;
    }
    JS_FreeValue(ctx, v);
    return 0;
}

/* =========================================================================
   2. Talisman C99 Kernels
   ========================================================================= */

static int32_t yg_levenshtein_u16(JSContext *ctx, const uint16_t *a, size_t la,
                                  const uint16_t *b, size_t lb, int *oom, int *interrupted)
{
    size_t s = 0, i, j;
    int32_t row_stack[256];
    int32_t *row = row_stack;
    int32_t res;

    *oom = 0;
    *interrupted = 0;
    while (s < la && s < lb && a[s] == b[s])
        s++;
    while (la > s && lb > s && a[la - 1] == b[lb - 1]) {
        la--;
        lb--;
    }
    a += s;
    b += s;
    la -= s;
    lb -= s;

    if (la == 0)
        return (int32_t)lb;
    if (lb == 0)
        return (int32_t)la;

    if (lb > la) {
        const uint16_t *tp = a;
        size_t tl = la;
        a = b;
        b = tp;
        la = lb;
        lb = tl;
    }

    if (lb + 1 > sizeof(row_stack) / sizeof(row_stack[0])) {
        row = (int32_t *)malloc((lb + 1) * sizeof(int32_t));
        if (!row) {
            *oom = 1;
            return 0;
        }
    }

    for (j = 0; j <= lb; j++)
        row[j] = (int32_t)j;

    for (i = 1; i <= la; i++) {
        int32_t prev_diag;
        uint16_t ca;
        if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
            if (row != row_stack)
                free(row);
            *interrupted = 1;
            return 0;
        }
        prev_diag = row[0];
        ca = a[i - 1];
        row[0] = (int32_t)i;
        for (j = 1; j <= lb; j++) {
            int32_t old = row[j];
            if (ca == b[j - 1]) {
                row[j] = prev_diag;
            } else {
                int32_t mn = prev_diag;
                if (old < mn) mn = old;
                if (row[j - 1] < mn) mn = row[j - 1];
                row[j] = mn + 1;
            }
            prev_diag = old;
        }
    }

    res = row[lb];
    if (row != row_stack)
        free(row);
    return res;
}

static JSValue js_yg_talisman_levenshtein(JSContext *ctx, JSValueConst this_val,
                                          int argc, JSValueConst *argv)
{
    const uint16_t *a, *b;
    size_t la = 0, lb = 0;
    int oom = 0, interrupted = 0;
    int32_t d;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a)
        return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }
    if (la > 0x3fffffffu || lb > 0x3fffffffu) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_UNDEFINED;
    }
    d = yg_levenshtein_u16(ctx, a, la, b, lb, &oom, &interrupted);
    JS_FreeCStringUTF16(ctx, a);
    JS_FreeCStringUTF16(ctx, b);
    if (interrupted)
        return JS_ThrowInternalError(ctx, "interrupted");
    if (oom)
        return JS_ThrowOutOfMemory(ctx);
    return JS_NewInt32(ctx, d);
}

/* Exact banded Levenshtein matching talisman/metrics/levenshtein.js#limited */
static JSValue js_yg_talisman_levenshtein_limited(JSContext *ctx, JSValueConst this_val,
                                                  int argc, JSValueConst *argv)
{
    double max_f = 0.0;
    const uint16_t *orig_a, *orig_b, *a, *b;
    size_t la = 0, lb = 0, start = 0, i, j, diff, offset, j_start, j_end, max_u;
    int32_t v0_stack[256];
    int32_t *v0 = v0_stack;
    int32_t current = 0;
    int have_max;
    (void)this_val;

    if (argc < 3 || !JS_IsString(argv[1]) || !JS_IsString(argv[2]))
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &max_f, argv[0]))
        return JS_EXCEPTION;
    if (isnan(max_f))
        return JS_UNDEFINED;
    if (max_f != floor(max_f) && !isinf(max_f))
        return JS_UNDEFINED;

    orig_a = JS_ToCStringLenUTF16(ctx, &la, argv[1]);
    if (!orig_a)
        return JS_EXCEPTION;
    orig_b = JS_ToCStringLenUTF16(ctx, &lb, argv[2]);
    if (!orig_b) {
        JS_FreeCStringUTF16(ctx, orig_a);
        return JS_EXCEPTION;
    }
    if (la > 0x1fffffffu || lb > 0x1fffffffu) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_UNDEFINED;
    }

    if (la == lb && (la == 0 || memcmp(orig_a, orig_b, la * sizeof(uint16_t)) == 0)) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_NewInt32(ctx, 0);
    }
    if (max_f < 0.0) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_NewFloat64(ctx, INFINITY);
    }
    if (isinf(max_f)) {
        int oom = 0, interrupted = 0;
        int32_t d = yg_levenshtein_u16(ctx, orig_a, la, orig_b, lb, &oom, &interrupted);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        if (interrupted)
            return JS_ThrowInternalError(ctx, "interrupted");
        if (oom)
            return JS_ThrowOutOfMemory(ctx);
        return JS_NewInt32(ctx, d);
    }

    a = orig_a;
    b = orig_b;
    if (la > lb) {
        const uint16_t *tp = a;
        size_t tl = la;
        a = b;
        b = tp;
        la = lb;
        lb = tl;
    }
    if (la == 0) {
        JSValue r = ((double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }
    while (la > 0 && a[la - 1] == b[lb - 1]) {
        la--;
        lb--;
    }
    if (la == 0) {
        JSValue r = ((double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }
    while (start < la && a[start] == b[start])
        start++;
    a += start;
    b += start;
    la -= start;
    lb -= start;
    if (la == 0) {
        JSValue r = ((double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }

    diff = lb - la;
    if (max_f >= (double)lb) {
        max_u = lb;
    } else {
        max_u = (size_t)max_f;
        if (diff > max_u) {
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_NewFloat64(ctx, INFINITY);
        }
    }

    if (lb > sizeof(v0_stack) / sizeof(v0_stack[0])) {
        v0 = (int32_t *)malloc(lb * sizeof(int32_t));
        if (!v0) {
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowOutOfMemory(ctx);
        }
    }

    for (i = 0; i < max_u; i++)
        v0[i] = (int32_t)(i + 1);
    for (; i < lb; i++)
        v0[i] = (int32_t)(max_u + 1);

    offset = max_u - diff;
    have_max = (max_u < lb);
    j_start = 0;
    j_end = max_u;

    for (i = 0; i < la; i++) {
        int32_t left;
        uint16_t char_a;
        if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
            if (v0 != v0_stack) free(v0);
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowInternalError(ctx, "interrupted");
        }
        left = (int32_t)i;
        char_a = a[i];
        current = (int32_t)(i + 1);
        if (i > offset) j_start++;
        if (j_end < lb) j_end++;

        for (j = j_start; j < j_end; j++) {
            int32_t above = current;
            current = left;
            left = v0[j];
            if (char_a != b[j]) {
                if (left < current) current = left;
                if (above < current) current = above;
                current++;
            }
            v0[j] = current;
        }
        if (have_max && v0[i + diff] > (int32_t)max_u) {
            if (v0 != v0_stack) free(v0);
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_NewFloat64(ctx, INFINITY);
        }
    }

    if (v0 != v0_stack) free(v0);
    JS_FreeCStringUTF16(ctx, orig_a);
    JS_FreeCStringUTF16(ctx, orig_b);
    return (current <= (int32_t)max_u) ? JS_NewInt32(ctx, current) : JS_NewFloat64(ctx, INFINITY);
}

/* Exact SoftWx OSA Damerau-Levenshtein matching talisman/metrics/damerau-levenshtein.js */
static JSValue yg_talisman_dl_impl(JSContext *ctx, JSValueConst a_val, JSValueConst b_val,
                                   int limited, double max_f)
{
    const uint16_t *orig_a, *orig_b, *a, *b;
    size_t la = 0, lb = 0, start = 0, i, j, diff = 0, offset = 0, j_start = 0, j_end = 0, max_u = 0;
    int32_t v0_stack[256], v2_stack[256];
    int32_t *v0 = v0_stack, *v2 = v2_stack;
    int32_t current = 0, sentinel;
    int have_max = 0;
    uint16_t char_a = 0;

    orig_a = JS_ToCStringLenUTF16(ctx, &la, a_val);
    if (!orig_a)
        return JS_EXCEPTION;
    orig_b = JS_ToCStringLenUTF16(ctx, &lb, b_val);
    if (!orig_b) {
        JS_FreeCStringUTF16(ctx, orig_a);
        return JS_EXCEPTION;
    }
    if (la > 0x1fffffffu || lb > 0x1fffffffu) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_UNDEFINED;
    }

    if (la == lb && (la == 0 || memcmp(orig_a, orig_b, la * sizeof(uint16_t)) == 0)) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_NewInt32(ctx, 0);
    }
    if (limited && max_f < 0.0) {
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return JS_NewFloat64(ctx, INFINITY);
    }
    if (limited && isinf(max_f))
        limited = 0;

    a = orig_a;
    b = orig_b;
    if (la > lb) {
        const uint16_t *tp = a;
        size_t tl = la;
        a = b;
        b = tp;
        la = lb;
        lb = tl;
    }
    if (la == 0) {
        JSValue r = (limited && (double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }
    while (la > 0 && a[la - 1] == b[lb - 1]) {
        la--;
        lb--;
    }
    if (la == 0) {
        JSValue r = (limited && (double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }
    while (start < la && a[start] == b[start])
        start++;
    a += start;
    b += start;
    la -= start;
    lb -= start;
    if (la == 0) {
        JSValue r = (limited && (double)lb > max_f) ? JS_NewFloat64(ctx, INFINITY) : JS_NewInt32(ctx, (int32_t)lb);
        JS_FreeCStringUTF16(ctx, orig_a);
        JS_FreeCStringUTF16(ctx, orig_b);
        return r;
    }

    if (limited) {
        diff = lb - la;
        if (max_f >= (double)lb) {
            max_u = lb;
        } else {
            max_u = (size_t)max_f;
            if (diff > max_u) {
                JS_FreeCStringUTF16(ctx, orig_a);
                JS_FreeCStringUTF16(ctx, orig_b);
                return JS_NewFloat64(ctx, INFINITY);
            }
        }
        offset = max_u - diff;
        have_max = (max_u < lb);
        j_start = 0;
        j_end = max_u;
    } else {
        j_start = 0;
        j_end = lb;
    }

    if (lb > sizeof(v0_stack) / sizeof(v0_stack[0])) {
        v0 = (int32_t *)malloc(lb * sizeof(int32_t));
        v2 = (int32_t *)malloc(lb * sizeof(int32_t));
        if (!v0 || !v2) {
            free(v0);
            free(v2);
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowOutOfMemory(ctx);
        }
    }

    sentinel = (int32_t)(la + lb + 2);
    if (limited) {
        for (i = 0; i < max_u; i++) {
            v0[i] = (int32_t)(i + 1);
            v2[i] = sentinel;
        }
        for (; i < lb; i++) {
            v0[i] = (int32_t)(max_u + 1);
            v2[i] = sentinel;
        }
    } else {
        for (i = 0; i < lb; i++) {
            v0[i] = (int32_t)(i + 1);
            v2[i] = sentinel;
        }
    }

    char_a = a[0];
    for (i = 0; i < la; i++) {
        uint16_t prev_char_a;
        int32_t next_trans_cost = 0;
        uint16_t char_b;
        int32_t left;
        if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
            if (v0 != v0_stack) {
                free(v0);
                free(v2);
            }
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowInternalError(ctx, "interrupted");
        }
        prev_char_a = char_a;
        char_b = b[0];
        left = (int32_t)i;
        current = (int32_t)(i + 1);
        char_a = a[i];

        if (limited) {
            if (i > offset) j_start++;
            if (j_end < lb) j_end++;
        }

        for (j = j_start; j < j_end; j++) {
            int32_t above = current;
            uint16_t prev_char_b = char_b;
            int32_t this_trans_cost = next_trans_cost;

            char_b = b[j];
            next_trans_cost = v2[j];
            v2[j] = current = left;
            left = v0[j];

            if (char_a != char_b) {
                if (left < current) current = left;
                if (above < current) current = above;
                current++;
                if (i != 0 && j != 0 && char_a == prev_char_b && char_b == prev_char_a) {
                    this_trans_cost++;
                    if (this_trans_cost < current)
                        current = this_trans_cost;
                }
            }
            v0[j] = current;
        }
        if (limited && have_max && v0[i + diff] > (int32_t)max_u) {
            if (v0 != v0_stack) {
                free(v0);
                free(v2);
            }
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_NewFloat64(ctx, INFINITY);
        }
    }

    if (v0 != v0_stack) {
        free(v0);
        free(v2);
    }
    JS_FreeCStringUTF16(ctx, orig_a);
    JS_FreeCStringUTF16(ctx, orig_b);
    if (limited && current > (int32_t)max_u)
        return JS_NewFloat64(ctx, INFINITY);
    return JS_NewInt32(ctx, current);
}

static JSValue js_yg_talisman_damerau_levenshtein(JSContext *ctx, JSValueConst this_val,
                                                  int argc, JSValueConst *argv)
{
    (void)this_val;
    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    return yg_talisman_dl_impl(ctx, argv[0], argv[1], 0, 0.0);
}

static JSValue js_yg_talisman_damerau_levenshtein_limited(JSContext *ctx, JSValueConst this_val,
                                                          int argc, JSValueConst *argv)
{
    double max_f = 0.0;
    (void)this_val;
    if (argc < 3 || !JS_IsString(argv[1]) || !JS_IsString(argv[2]))
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &max_f, argv[0]))
        return JS_EXCEPTION;
    if (isnan(max_f))
        return JS_UNDEFINED;
    if (max_f != floor(max_f) && !isinf(max_f))
        return JS_UNDEFINED;
    return yg_talisman_dl_impl(ctx, argv[1], argv[2], 1, max_f);
}

/* Exact Jaro matching talisman/metrics/jaro.js */
static double yg_jaro_u16(JSContext *ctx, const uint16_t *a, size_t la,
                          const uint16_t *b, size_t lb, int *oom, int *interrupted)
{
    const uint16_t *mn, *mx;
    size_t lmn, lmx, range, i, j, matches = 0, transpositions = 0, k;
    uint8_t mn_stack[256], mx_stack[256];
    uint8_t *mn_m = mn_stack, *mx_m = mx_stack;
    double m_d;

    *oom = 0;
    *interrupted = 0;
    if (la == lb && (la == 0 || memcmp(a, b, la * sizeof(uint16_t)) == 0))
        return 1.0;
    if (la == 0 || lb == 0)
        return 0.0;

    if (la > lb) {
        mx = a; lmx = la;
        mn = b; lmn = lb;
    } else {
        mx = b; lmx = lb;
        mn = a; lmn = la;
    }

    range = (lmx / 2 > 0) ? (lmx / 2 - 1) : 0;
    if (lmn > sizeof(mn_stack)) {
        mn_m = (uint8_t *)calloc(lmn, 1);
        if (!mn_m) { *oom = 1; return 0.0; }
    } else {
        memset(mn_stack, 0, lmn);
    }
    if (lmx > sizeof(mx_stack)) {
        mx_m = (uint8_t *)calloc(lmx, 1);
        if (!mx_m) {
            if (mn_m != mn_stack) free(mn_m);
            *oom = 1;
            return 0.0;
        }
    } else {
        memset(mx_stack, 0, lmx);
    }

    for (i = 0; i < lmn; i++) {
        uint16_t ch;
        size_t xi, xn;
        if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
            if (mn_m != mn_stack) free(mn_m);
            if (mx_m != mx_stack) free(mx_m);
            *interrupted = 1;
            return 0.0;
        }
        ch = mn[i];
        xi = (i > range) ? (i - range) : 0;
        xn = i + range + 1;
        if (xn > lmx) xn = lmx;
        for (j = xi; j < xn; j++) {
            if (!mx_m[j] && ch == mx[j]) {
                mn_m[i] = 1;
                mx_m[j] = 1;
                matches++;
                break;
            }
        }
    }

    if (matches == 0) {
        if (mn_m != mn_stack) free(mn_m);
        if (mx_m != mx_stack) free(mx_m);
        return 0.0;
    }

    k = 0;
    for (i = 0; i < lmn; i++) {
        if (!mn_m[i])
            continue;
        while (!mx_m[k])
            k++;
        if (mn[i] != mx[k])
            transpositions++;
        k++;
    }

    if (mn_m != mn_stack) free(mn_m);
    if (mx_m != mx_stack) free(mx_m);

    m_d = (double)matches;
    return (m_d / (double)la + m_d / (double)lb + (m_d - (double)(transpositions >> 1)) / m_d) / 3.0;
}

static JSValue js_yg_talisman_jaro(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    const uint16_t *a, *b;
    size_t la = 0, lb = 0;
    int oom = 0, interrupted = 0;
    double score;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }
    score = yg_jaro_u16(ctx, a, la, b, lb, &oom, &interrupted);
    JS_FreeCStringUTF16(ctx, a);
    JS_FreeCStringUTF16(ctx, b);
    if (interrupted) return JS_ThrowInternalError(ctx, "interrupted");
    if (oom) return JS_ThrowOutOfMemory(ctx);
    return JS_NewFloat64(ctx, score);
}

static JSValue js_yg_talisman_jaro_winkler(JSContext *ctx, JSValueConst this_val,
                                           int argc, JSValueConst *argv)
{
    double boost = 0.7, scaling = 0.1;
    const uint16_t *a, *b;
    size_t la = 0, lb = 0, limit, l = 0, i;
    int oom = 0, interrupted = 0;
    double dj;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    if (argc >= 3 && !JS_IsUndefined(argv[2])) {
        if (JS_ToFloat64(ctx, &boost, argv[2]))
            return JS_EXCEPTION;
    }
    if (argc >= 4 && !JS_IsUndefined(argv[3])) {
        if (JS_ToFloat64(ctx, &scaling, argv[3]))
            return JS_EXCEPTION;
    }
    if (isnan(boost) || isnan(scaling) || scaling > 0.25 || boost < 0.0 || boost > 1.0)
        return JS_UNDEFINED;

    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }
    if (la == lb && (la == 0 || memcmp(a, b, la * sizeof(uint16_t)) == 0)) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewFloat64(ctx, 1.0);
    }
    dj = yg_jaro_u16(ctx, a, la, b, lb, &oom, &interrupted);
    if (!oom && !interrupted && dj >= boost) {
        limit = la < lb ? la : lb;
        if (limit > 4) limit = 4;
        for (i = 0; i < limit; i++) {
            if (a[i] == b[i]) l++;
            else break;
        }
        dj = dj + (double)l * scaling * (1.0 - dj);
    }
    JS_FreeCStringUTF16(ctx, a);
    JS_FreeCStringUTF16(ctx, b);
    if (interrupted) return JS_ThrowInternalError(ctx, "interrupted");
    if (oom) return JS_ThrowOutOfMemory(ctx);
    return JS_NewFloat64(ctx, dj);
}

static JSValue js_yg_talisman_hamming(JSContext *ctx, JSValueConst this_val,
                                      int argc, JSValueConst *argv)
{
    const uint16_t *a, *b;
    size_t la = 0, lb = 0, i, dist = 0;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }
    if (la != lb) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_UNDEFINED; /* let JS throw exact upstream Error */
    }
    for (i = 0; i < la; i++) {
        if (a[i] != b[i])
            dist++;
    }
    JS_FreeCStringUTF16(ctx, a);
    JS_FreeCStringUTF16(ctx, b);
    return JS_NewInt64(ctx, (int64_t)dist);
}

static JSValue js_yg_talisman_hamming_bitwise(JSContext *ctx, JSValueConst this_val,
                                              int argc, JSValueConst *argv)
{
    int32_t a = 0, b = 0;
    (void)this_val;
    if (argc < 2)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &a, argv[0]) || JS_ToInt32(ctx, &b, argv[1]))
        return JS_EXCEPTION;
    return JS_NewUint32(ctx, yg_popcnt32((uint32_t)(a ^ b)));
}

/* Linear-time DC3 + Kasai LCP for Longest Common Substring (matching talisman/metrics/lcs.js) */
static inline int yg_leq2(int32_t a1, int32_t a2, int32_t b1, int32_t b2)
{
    return (a1 < b1 || (a1 == b1 && a2 <= b2));
}

static inline int yg_leq3(int32_t a1, int32_t a2, int32_t a3,
                          int32_t b1, int32_t b2, int32_t b3)
{
    return (a1 < b1 || (a1 == b1 && yg_leq2(a2, a3, b2, b3)));
}

static int yg_radix_pass(const int32_t *a, int32_t *b, const int32_t *r,
                         int32_t n, int32_t K)
{
    int32_t *c = (int32_t *)calloc((size_t)(K + 1), sizeof(int32_t));
    int32_t i, sum;
    if (!c) return 0;
    for (i = 0; i < n; i++) c[r[a[i]]]++;
    for (i = 0, sum = 0; i <= K; i++) {
        int32_t t = c[i];
        c[i] = sum;
        sum += t;
    }
    for (i = 0; i < n; i++) b[c[r[a[i]]]++] = a[i];
    free(c);
    return 1;
}

static int yg_dc3(const int32_t *s, int32_t *SA, int32_t n, int32_t K)
{
    int32_t n0 = (n + 2) / 3, n1 = (n + 1) / 3, n2 = n / 3, n02 = n0 + n2;
    int32_t *s12 = NULL, *SA12 = NULL, *s0 = NULL, *SA0 = NULL;
    int32_t i, j, name, c0, c1, c2, p, t, k;
    int ok = 0;

    if (n <= 0) return 1;
    if (n == 1) { SA[0] = 0; return 1; }

    s12 = (int32_t *)calloc((size_t)(n02 + 3), sizeof(int32_t));
    SA12 = (int32_t *)calloc((size_t)(n02 + 3), sizeof(int32_t));
    s0 = (int32_t *)malloc((size_t)n0 * sizeof(int32_t));
    SA0 = (int32_t *)malloc((size_t)n0 * sizeof(int32_t));
    if (!s12 || !SA12 || !s0 || !SA0) goto cleanup;

    for (i = 0, j = 0; i < n + (n0 - n1); i++)
        if (i % 3 != 0) s12[j++] = i;

    if (!yg_radix_pass(s12, SA12, s + 2, n02, K)) goto cleanup;
    if (!yg_radix_pass(SA12, s12, s + 1, n02, K)) goto cleanup;
    if (!yg_radix_pass(s12, SA12, s, n02, K)) goto cleanup;

    name = 0; c0 = -1; c1 = -1; c2 = -1;
    for (i = 0; i < n02; i++) {
        if (s[SA12[i]] != c0 || s[SA12[i] + 1] != c1 || s[SA12[i] + 2] != c2) {
            name++;
            c0 = s[SA12[i]]; c1 = s[SA12[i] + 1]; c2 = s[SA12[i] + 2];
        }
        if (SA12[i] % 3 == 1) s12[SA12[i] / 3] = name;
        else s12[SA12[i] / 3 + n0] = name;
    }

    if (name < n02) {
        if (!yg_dc3(s12, SA12, n02, name)) goto cleanup;
        for (i = 0; i < n02; i++) s12[SA12[i]] = i + 1;
    } else {
        for (i = 0; i < n02; i++) SA12[s12[i] - 1] = i;
    }

    for (i = 0, j = 0; i < n02; i++)
        if (SA12[i] < n0) s0[j++] = 3 * SA12[i];
    if (!yg_radix_pass(s0, SA0, s, n0, K)) goto cleanup;

    for (p = 0, t = n0 - n1, k = 0; k < n; k++) {
        int32_t idx12 = (SA12[t] < n0 ? SA12[t] * 3 + 1 : (SA12[t] - n0) * 3 + 2);
        int32_t idx0 = SA0[p];
        int cmp;
        if (SA12[t] < n0)
            cmp = yg_leq2(s[idx12], s12[SA12[t] + n0], s[idx0], s12[idx0 / 3]);
        else
            cmp = yg_leq3(s[idx12], s[idx12 + 1], s12[SA12[t] - n0 + 1],
                          s[idx0], s[idx0 + 1], s12[idx0 / 3 + n0]);
        if (cmp) {
            SA[k] = idx12; t++;
            if (t == n02)
                for (k++; p < n0; p++, k++) SA[k] = SA0[p];
        } else {
            SA[k] = idx0; p++;
            if (p == n0)
                for (k++; t < n02; t++, k++)
                    SA[k] = (SA12[t] < n0 ? SA12[t] * 3 + 1 : (SA12[t] - n0) * 3 + 2);
        }
    }
    ok = 1;

cleanup:
    free(s12); free(SA12); free(s0); free(SA0);
    return ok;
}

/* talismanLcs(a, b) -> integer length of longest common substring (matches talisman/metrics/lcs.js) */
static JSValue js_yg_talisman_lcs(JSContext *ctx, JSValueConst this_val,
                                  int argc, JSValueConst *argv)
{
    const uint16_t *a, *b;
    size_t la = 0, lb = 0, i, j;
    int32_t best = 0;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }
    if (la == 0 || lb == 0) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt32(ctx, 0);
    }

    /* Small-string stack DP fast path (zero malloc, L1 cache resident) */
    if (la <= 128 && lb <= 128) {
        int32_t dp[129];
        memset(dp, 0, (lb + 1) * sizeof(int32_t));
        for (i = 0; i < la; i++) {
            uint16_t ca = a[i];
            for (j = lb; j > 0; j--) {
                if (ca == b[j - 1]) {
                    int32_t v = dp[j - 1] + 1;
                    dp[j] = v;
                    if (v > best) best = v;
                } else {
                    dp[j] = 0;
                }
            }
        }
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt32(ctx, best);
    }

    /* Linear O(la + lb) DC3 + Kasai LCP path */
    if (la + lb + 1 > 0x0fffffffu) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_ThrowRangeError(ctx, "talismanLcs input too large");
    }
    {
        size_t total = la + 1 + lb;
        int32_t *s = (int32_t *)calloc(total + 3, sizeof(int32_t));
        int32_t *sa = (int32_t *)malloc(total * sizeof(int32_t));
        int32_t *rank = (int32_t *)malloc(total * sizeof(int32_t));
        int32_t max_c = 1, h = 0;

        if (!s || !sa || !rank) {
            free(s); free(sa); free(rank);
            JS_FreeCStringUTF16(ctx, a);
            JS_FreeCStringUTF16(ctx, b);
            return JS_ThrowOutOfMemory(ctx);
        }
        for (i = 0; i < la; i++) {
            int32_t v = (int32_t)a[i] + 2;
            s[i] = v;
            if (v > max_c) max_c = v;
        }
        s[la] = 1; /* unique separator strictly below all shifted chars */
        for (j = 0; j < lb; j++) {
            int32_t v = (int32_t)b[j] + 2;
            s[la + 1 + j] = v;
            if (v > max_c) max_c = v;
        }
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);

        if (qjs_rt_is_interrupted(ctx)) {
            free(s); free(sa); free(rank);
            return JS_ThrowInternalError(ctx, "interrupted");
        }
        if (!yg_dc3(s, sa, (int32_t)total, max_c)) {
            free(s); free(sa); free(rank);
            return JS_ThrowOutOfMemory(ctx);
        }
        for (i = 0; i < total; i++)
            rank[sa[i]] = (int32_t)i;

        /* Kasai's O(n) LCP algorithm */
        for (i = 0; i < total; i++) {
            int32_t r;
            if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                free(s); free(sa); free(rank);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            r = rank[i];
            if (r > 0) {
                int32_t prev = sa[r - 1];
                while (i + (size_t)h < total && (size_t)prev + (size_t)h < total &&
                       s[i + (size_t)h] == s[(size_t)prev + (size_t)h])
                    h++;
                if ((i < la && (size_t)prev > la) || (i > la && (size_t)prev < la)) {
                    if (h > best) best = h;
                }
                if (h > 0) h--;
            }
        }
        free(s); free(sa); free(rank);
        return JS_NewInt32(ctx, best);
    }
}

/* Exact unique-bigram Sorensen-Dice coefficient matching talisman/metrics/dice.js */
typedef struct {
    uint32_t key;
    uint8_t state; /* 0 = empty, 1 = in A, 2 = in B only, 3 = in both A and B */
} YgBigramSlot;

static JSValue js_yg_talisman_dice(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    const uint16_t *a, *b;
    size_t la = 0, lb = 0, na, nb, cap = 64, mask, i;
    size_t size_a = 0, size_b = 0, inter = 0;
    YgBigramSlot stack_slots[256];
    YgBigramSlot *slots = stack_slots;
    double res;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }

    if (la == lb && (la == 0 || memcmp(a, b, la * sizeof(uint16_t)) == 0)) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewFloat64(ctx, 1.0);
    }
    if (la == 1 && lb == 1) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewFloat64(ctx, 0.0);
    }

    na = la >= 2 ? la - 1 : 0;
    nb = lb >= 2 ? lb - 1 : 0;
    if (na == 0 && nb == 0) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewFloat64(ctx, NAN);
    }
    if (na == 0 || nb == 0) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewFloat64(ctx, 0.0);
    }

    while (cap < (na + nb + 4) * 2) {
        if (cap > ((size_t)1 << 26)) {
            JS_FreeCStringUTF16(ctx, a);
            JS_FreeCStringUTF16(ctx, b);
            return JS_UNDEFINED;
        }
        cap <<= 1;
    }
    if (cap > sizeof(stack_slots) / sizeof(stack_slots[0])) {
        slots = (YgBigramSlot *)calloc(cap, sizeof(YgBigramSlot));
        if (!slots) {
            JS_FreeCStringUTF16(ctx, a);
            JS_FreeCStringUTF16(ctx, b);
            return JS_ThrowOutOfMemory(ctx);
        }
    } else {
        memset(stack_slots, 0, cap * sizeof(YgBigramSlot));
    }
    mask = cap - 1;

    for (i = 0; i < na; i++) {
        uint32_t k = ((uint32_t)a[i] << 16) | (uint32_t)a[i + 1];
        size_t idx = ((size_t)k * 2654435761u) & mask;
        for (;;) {
            if (slots[idx].state == 0) {
                slots[idx].key = k;
                slots[idx].state = 1;
                size_a++;
                break;
            }
            if (slots[idx].key == k)
                break;
            idx = (idx + 1) & mask;
        }
    }

    for (i = 0; i < nb; i++) {
        uint32_t k = ((uint32_t)b[i] << 16) | (uint32_t)b[i + 1];
        size_t idx = ((size_t)k * 2654435761u) & mask;
        for (;;) {
            if (slots[idx].state == 0) {
                slots[idx].key = k;
                slots[idx].state = 2;
                size_b++;
                break;
            }
            if (slots[idx].key == k) {
                if (slots[idx].state == 1) {
                    slots[idx].state = 3;
                    size_b++;
                    inter++;
                }
                break;
            }
            idx = (idx + 1) & mask;
        }
    }

    if (slots != stack_slots) free(slots);
    JS_FreeCStringUTF16(ctx, a);
    JS_FreeCStringUTF16(ctx, b);

    res = (double)inter / ((double)inter + 0.5 * (double)(size_a - inter) + 0.5 * (double)(size_b - inter));
    return JS_NewFloat64(ctx, res);
}

/* Exact SIFT4 matching talisman/metrics/sift4.js (both without & with transpositions) */
typedef struct {
    int64_t c1;
    int64_t c2;
    uint8_t is_trans;
} YgSift4Off;

static JSValue js_yg_talisman_sift4(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    int64_t max_offset = 5;
    double max_dist_f = 0.0;
    int has_max_dist = 0;
    int with_trans = 0;
    const uint16_t *a, *b;
    size_t la = 0, lb = 0;
    int64_t ca = 0, cb = 0, lcss = 0, local_cs = 0, trans = 0;
    int64_t max_ab;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    if (argc >= 3 && !JS_IsUndefined(argv[2]) && !JS_IsNull(argv[2])) {
        if (JS_ToInt64(ctx, &max_offset, argv[2]))
            return JS_EXCEPTION;
        if (max_offset <= 0)
            max_offset = 5;
    }
    if (argc >= 4 && !JS_IsUndefined(argv[3]) && !JS_IsNull(argv[3])) {
        if (JS_ToFloat64(ctx, &max_dist_f, argv[3]))
            return JS_EXCEPTION;
        if (isnan(max_dist_f))
            return JS_UNDEFINED;
        if (max_dist_f != 0.0)
            has_max_dist = 1;
    }
    if (argc >= 5 && !JS_IsUndefined(argv[4])) {
        int bval = JS_ToBool(ctx, argv[4]);
        if (bval < 0) return JS_EXCEPTION;
        with_trans = bval;
    }

    a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!a) return JS_EXCEPTION;
    b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!b) {
        JS_FreeCStringUTF16(ctx, a);
        return JS_EXCEPTION;
    }

    if (la == lb && (la == 0 || memcmp(a, b, la * sizeof(uint16_t)) == 0)) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt32(ctx, 0);
    }
    max_ab = (int64_t)(la > lb ? la : lb);
    if (la == 0 || lb == 0) {
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt64(ctx, max_ab);
    }

    if (!with_trans) {
        size_t iter_cnt = 0;
        while (ca < (int64_t)la && cb < (int64_t)lb) {
            if ((++iter_cnt & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                JS_FreeCStringUTF16(ctx, a);
                JS_FreeCStringUTF16(ctx, b);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            if (a[ca] == b[cb]) {
                local_cs++;
            } else {
                int64_t i;
                lcss += local_cs;
                local_cs = 0;
                if (ca != cb)
                    ca = cb = (ca > cb ? ca : cb);
                for (i = 0; i < max_offset && (i < (int64_t)la - ca || i < (int64_t)lb - cb); i++) {
                    if (cb < (int64_t)lb && ca + i < (int64_t)la && a[ca + i] == b[cb]) {
                        ca += i;
                        local_cs++;
                        break;
                    }
                    if (ca < (int64_t)la && cb + i < (int64_t)lb && a[ca] == b[cb + i]) {
                        cb += i;
                        local_cs++;
                        break;
                    }
                }
            }
            ca++;
            cb++;
            if (has_max_dist) {
                double td = (double)((ca > cb ? ca : cb) - lcss);
                if (td == max_dist_f) {
                    JS_FreeCStringUTF16(ctx, a);
                    JS_FreeCStringUTF16(ctx, b);
                    return JS_NewFloat64(ctx, max_dist_f);
                }
                if (td > max_dist_f) {
                    JS_FreeCStringUTF16(ctx, a);
                    JS_FreeCStringUTF16(ctx, b);
                    return JS_NewFloat64(ctx, INFINITY);
                }
            }
        }
        lcss += local_cs;
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt64(ctx, max_ab - lcss);
    } else {
        YgSift4Off stack_offs[64];
        YgSift4Off *offs = stack_offs;
        size_t offs_len = 0, offs_cap = 64, iter_cnt = 0;

        while (ca < (int64_t)la && cb < (int64_t)lb) {
            if ((++iter_cnt & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                if (offs != stack_offs) free(offs);
                JS_FreeCStringUTF16(ctx, a);
                JS_FreeCStringUTF16(ctx, b);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            if (a[ca] == b[cb]) {
                uint8_t is_trans = 0;
                size_t i = 0;
                local_cs++;
                while (i < offs_len) {
                    YgSift4Off *o = &offs[i];
                    if (ca <= o->c1 || cb <= o->c2) {
                        int64_t d_cur = cb >= ca ? (cb - ca) : (ca - cb);
                        int64_t d_old = o->c2 >= o->c1 ? (o->c2 - o->c1) : (o->c1 - o->c2);
                        is_trans = (d_cur >= d_old) ? 1 : 0;
                        if (is_trans) {
                            trans++;
                        } else if (!o->is_trans) {
                            o->is_trans = 1;
                            trans++;
                        }
                        break;
                    } else {
                        if (ca > o->c2 && cb > o->c1) {
                            if (i + 1 < offs_len)
                                memmove(&offs[i], &offs[i + 1], (offs_len - i - 1) * sizeof(YgSift4Off));
                            offs_len--;
                        } else {
                            i++;
                        }
                    }
                }
                if (offs_len >= offs_cap) {
                    size_t nc = offs_cap * 2;
                    YgSift4Off *no = (offs == stack_offs)
                                         ? (YgSift4Off *)malloc(nc * sizeof(YgSift4Off))
                                         : (YgSift4Off *)realloc(offs, nc * sizeof(YgSift4Off));
                    if (!no) {
                        if (offs != stack_offs) free(offs);
                        JS_FreeCStringUTF16(ctx, a);
                        JS_FreeCStringUTF16(ctx, b);
                        return JS_ThrowOutOfMemory(ctx);
                    }
                    if (offs == stack_offs)
                        memcpy(no, stack_offs, offs_len * sizeof(YgSift4Off));
                    offs = no;
                    offs_cap = nc;
                }
                offs[offs_len++] = (YgSift4Off){ca, cb, is_trans};
            } else {
                int64_t i;
                lcss += local_cs;
                local_cs = 0;
                if (ca != cb)
                    ca = cb = (ca < cb ? ca : cb);
                for (i = 0; i < max_offset && (i < (int64_t)la - ca || i < (int64_t)lb - cb); i++) {
                    if (cb < (int64_t)lb && ca + i < (int64_t)la && a[ca + i] == b[cb]) {
                        ca += i - 1;
                        cb--;
                        break;
                    }
                    if (ca < (int64_t)la && cb + i < (int64_t)lb && a[ca] == b[cb + i]) {
                        ca--;
                        cb += i - 1;
                        break;
                    }
                }
            }
            ca++;
            cb++;
            if (ca >= (int64_t)la || cb >= (int64_t)lb) {
                lcss += local_cs;
                local_cs = 0;
                ca = cb = (ca < cb ? ca : cb);
            }
            if (has_max_dist) {
                double td = (double)((ca > cb ? ca : cb) - lcss + trans);
                if (td == max_dist_f) {
                    if (offs != stack_offs) free(offs);
                    JS_FreeCStringUTF16(ctx, a);
                    JS_FreeCStringUTF16(ctx, b);
                    return JS_NewFloat64(ctx, max_dist_f);
                }
                if (td > max_dist_f) {
                    if (offs != stack_offs) free(offs);
                    JS_FreeCStringUTF16(ctx, a);
                    JS_FreeCStringUTF16(ctx, b);
                    return JS_NewFloat64(ctx, INFINITY);
                }
            }
        }
        lcss += local_cs;
        if (offs != stack_offs) free(offs);
        JS_FreeCStringUTF16(ctx, a);
        JS_FreeCStringUTF16(ctx, b);
        return JS_NewInt64(ctx, max_ab - lcss + trans);
    }
}

/* Vector metrics on TypedArrays:
   kind: 0=euclidean, 1=manhattan, 2=chebyshev, 3=canberra, 4=minkowski, 5=cosine, 6=squared-euclidean */
static JSValue js_yg_talisman_vector_metric(JSContext *ctx, JSValueConst this_val,
                                            int argc, JSValueConst *argv)
{
    int32_t kind = 0;
    double p = 2.0;
    YgTypedView va, vb;
    size_t i, n;
    (void)this_val;

    if (argc < 3)
        return JS_UNDEFINED;
    /* Coerce all scalar args FIRST before extracting raw TypedArray views. */
    if (JS_ToInt32(ctx, &kind, argv[0]))
        return JS_EXCEPTION;
    if (argc >= 4 && !JS_IsUndefined(argv[3])) {
        if (JS_ToFloat64(ctx, &p, argv[3]))
            return JS_EXCEPTION;
    }
    if (kind < 0 || kind > 6)
        return JS_UNDEFINED;
    if (kind == 4 && (isnan(p) || p < 1.0))
        return JS_UNDEFINED;

    if (!yg_get_typed_view(ctx, argv[1], &va) || !yg_get_typed_view(ctx, argv[2], &vb))
        return JS_UNDEFINED;
    if (va.len != vb.len)
        return JS_UNDEFINED;
    n = va.len;

    /* Fast path when both views are Float64Array */
    if (va.type == JS_TYPED_ARRAY_FLOAT64 && vb.type == JS_TYPED_ARRAY_FLOAT64) {
        const double *a = (const double *)va.ptr;
        const double *b = (const double *)vb.ptr;
        switch (kind) {
        case 0:
        case 6: {
            double s = 0.0;
            for (i = 0; i < n; i++) {
                double d = a[i] - b[i];
                s += d * d;
            }
            return JS_NewFloat64(ctx, kind == 0 ? sqrt(s) : s);
        }
        case 1: {
            double s = 0.0;
            for (i = 0; i < n; i++)
                s += fabs(a[i] - b[i]);
            return JS_NewFloat64(ctx, s);
        }
        case 2: {
            double mx = 0.0;
            for (i = 0; i < n; i++) {
                double d = fabs(a[i] - b[i]);
                if (isnan(d)) return JS_NewFloat64(ctx, NAN);
                if (d > mx) mx = d;
            }
            return JS_NewFloat64(ctx, mx);
        }
        case 3: {
            double s = 0.0;
            for (i = 0; i < n; i++)
                s += fabs(a[i] - b[i]) / (fabs(a[i]) + fabs(b[i]));
            return JS_NewFloat64(ctx, s);
        }
        case 4: {
            double s = 0.0;
            for (i = 0; i < n; i++)
                s += pow(fabs(a[i] - b[i]), p);
            return JS_NewFloat64(ctx, pow(s, 1.0 / p));
        }
        case 5: {
            double xx = 0.0, xy = 0.0, yy = 0.0;
            for (i = 0; i < n; i++) {
                double x = a[i], y = b[i];
                xx += x * x;
                yy += y * y;
                xy += x * y;
            }
            return JS_NewFloat64(ctx, xy / sqrt(xx * yy));
        }
        }
    }

    /* Fast path when both views are Float32Array */
    if (va.type == JS_TYPED_ARRAY_FLOAT32 && vb.type == JS_TYPED_ARRAY_FLOAT32) {
        const float *a = (const float *)va.ptr;
        const float *b = (const float *)vb.ptr;
        switch (kind) {
        case 0:
        case 6: {
            double s = 0.0;
            for (i = 0; i < n; i++) {
                double d = (double)a[i] - (double)b[i];
                s += d * d;
            }
            return JS_NewFloat64(ctx, kind == 0 ? sqrt(s) : s);
        }
        case 1: {
            double s = 0.0;
            for (i = 0; i < n; i++)
                s += fabs((double)a[i] - (double)b[i]);
            return JS_NewFloat64(ctx, s);
        }
        case 2: {
            double mx = 0.0;
            for (i = 0; i < n; i++) {
                double d = fabs((double)a[i] - (double)b[i]);
                if (isnan(d)) return JS_NewFloat64(ctx, NAN);
                if (d > mx) mx = d;
            }
            return JS_NewFloat64(ctx, mx);
        }
        case 3: {
            double s = 0.0;
            for (i = 0; i < n; i++) {
                double x = (double)a[i], y = (double)b[i];
                s += fabs(x - y) / (fabs(x) + fabs(y));
            }
            return JS_NewFloat64(ctx, s);
        }
        case 4: {
            double s = 0.0;
            for (i = 0; i < n; i++)
                s += pow(fabs((double)a[i] - (double)b[i]), p);
            return JS_NewFloat64(ctx, pow(s, 1.0 / p));
        }
        case 5: {
            double xx = 0.0, xy = 0.0, yy = 0.0;
            for (i = 0; i < n; i++) {
                double x = (double)a[i], y = (double)b[i];
                xx += x * x;
                yy += y * y;
                xy += x * y;
            }
            return JS_NewFloat64(ctx, xy / sqrt(xx * yy));
        }
        }
    }

    /* Generic TypedArray path */
    switch (kind) {
    case 0:
    case 6: {
        double s = 0.0;
        for (i = 0; i < n; i++) {
            double d = yg_tv_get_f64(&va, i) - yg_tv_get_f64(&vb, i);
            s += d * d;
        }
        return JS_NewFloat64(ctx, kind == 0 ? sqrt(s) : s);
    }
    case 1: {
        double s = 0.0;
        for (i = 0; i < n; i++)
            s += fabs(yg_tv_get_f64(&va, i) - yg_tv_get_f64(&vb, i));
        return JS_NewFloat64(ctx, s);
    }
    case 2: {
        double mx = 0.0;
        for (i = 0; i < n; i++) {
            double d = fabs(yg_tv_get_f64(&va, i) - yg_tv_get_f64(&vb, i));
            if (isnan(d)) return JS_NewFloat64(ctx, NAN);
            if (d > mx) mx = d;
        }
        return JS_NewFloat64(ctx, mx);
    }
    case 3: {
        double s = 0.0;
        for (i = 0; i < n; i++) {
            double x = yg_tv_get_f64(&va, i), y = yg_tv_get_f64(&vb, i);
            s += fabs(x - y) / (fabs(x) + fabs(y));
        }
        return JS_NewFloat64(ctx, s);
    }
    case 4: {
        double s = 0.0;
        for (i = 0; i < n; i++)
            s += pow(fabs(yg_tv_get_f64(&va, i) - yg_tv_get_f64(&vb, i)), p);
        return JS_NewFloat64(ctx, pow(s, 1.0 / p));
    }
    case 5: {
        double xx = 0.0, xy = 0.0, yy = 0.0;
        for (i = 0; i < n; i++) {
            double x = yg_tv_get_f64(&va, i), y = yg_tv_get_f64(&vb, i);
            xx += x * x;
            yy += y * y;
            xy += x * y;
        }
        return JS_NewFloat64(ctx, xy / sqrt(xx * yy));
    }
    default:
        return JS_UNDEFINED;
    }
}

/* Read-only IEEE 802.3 CRC32 lookup table (polynomial 0xEDB88320, zero mutable state) */
static const uint32_t YG_CRC32_TABLE[256] = {
    0x00000000u, 0x77073096u, 0xee0e612cu, 0x990951bau, 0x076dc419u, 0x706af48fu, 0xe963a535u, 0x9e6495a3u,
    0x0edb8832u, 0x79dcb8a4u, 0xe0d5e91eu, 0x97d2d988u, 0x09b64c2bu, 0x7eb17cbdu, 0xe7b82d07u, 0x90bf1d91u,
    0x1db71064u, 0x6ab020f2u, 0xf3b97148u, 0x84be41deu, 0x1adad47du, 0x6ddde4ebu, 0xf4d4b551u, 0x83d385c7u,
    0x136c9856u, 0x646ba8c0u, 0xfd62f97au, 0x8a65c9ecu, 0x14015c4fu, 0x63066cd9u, 0xfa0f3d63u, 0x8d080df5u,
    0x3b6e20c8u, 0x4c69105eu, 0xd56041e4u, 0xa2677172u, 0x3c03e4d1u, 0x4b04d447u, 0xd20d85fdu, 0xa50ab56bu,
    0x35b5a8fau, 0x42b2986cu, 0xdbbbc9d6u, 0xacbcf940u, 0x32d86ce3u, 0x45df5c75u, 0xdcd60dcfu, 0xabd13d59u,
    0x26d930acu, 0x51de003au, 0xc8d75180u, 0xbfd06116u, 0x21b4f4b5u, 0x56b3c423u, 0xcfba9599u, 0xb8bda50fu,
    0x2802b89eu, 0x5f058808u, 0xc60cd9b2u, 0xb10be924u, 0x2f6f7c87u, 0x58684c11u, 0xc1611dabu, 0xb6662d3du,
    0x76dc4190u, 0x01db7106u, 0x98d220bcu, 0xefd5102au, 0x71b18589u, 0x06b6b51fu, 0x9fbfe4a5u, 0xe8b8d433u,
    0x7807c9a2u, 0x0f00f934u, 0x9609a88eu, 0xe10e9818u, 0x7f6a0dbbu, 0x086d3d2du, 0x91646c97u, 0xe6635c01u,
    0x6b6b51f4u, 0x1c6c6162u, 0x856530d8u, 0xf262004eu, 0x6c0695edu, 0x1b01a57bu, 0x8208f4c1u, 0xf50fc457u,
    0x65b0d9c6u, 0x12b7e950u, 0x8bbeb8eau, 0xfcb9887cu, 0x62dd1ddfu, 0x15da2d49u, 0x8cd37cf3u, 0xfbd44c65u,
    0x4db26158u, 0x3ab551ceu, 0xa3bc0074u, 0xd4bb30e2u, 0x4adfa541u, 0x3dd895d7u, 0xa4d1c46du, 0xd3d6f4fbu,
    0x4369e96au, 0x346ed9fcu, 0xad678846u, 0xda60b8d0u, 0x44042d73u, 0x33031de5u, 0xaa0a4c5fu, 0xdd0d7cc9u,
    0x5005713cu, 0x270241aau, 0xbe0b1010u, 0xc90c2086u, 0x5768b525u, 0x206f85b3u, 0xb966d409u, 0xce61e49fu,
    0x5edef90eu, 0x29d9c998u, 0xb0d09822u, 0xc7d7a8b4u, 0x59b33d17u, 0x2eb40d81u, 0xb7bd5c3bu, 0xc0ba6cadu,
    0xedb88320u, 0x9abfb3b6u, 0x03b6e20cu, 0x74b1d29au, 0xead54739u, 0x9dd277afu, 0x04db2615u, 0x73dc1683u,
    0xe3630b12u, 0x94643b84u, 0x0d6d6a3eu, 0x7a6a5aa8u, 0xe40ecf0bu, 0x9309ff9du, 0x0a00ae27u, 0x7d079eb1u,
    0xf00f9344u, 0x8708a3d2u, 0x1e01f268u, 0x6906c2feu, 0xf762575du, 0x806567cbu, 0x196c3671u, 0x6e6b06e7u,
    0xfed41b76u, 0x89d32be0u, 0x10da7a5au, 0x67dd4accu, 0xf9b9df6fu, 0x8ebeeff9u, 0x17b7be43u, 0x60b08ed5u,
    0xd6d6a3e8u, 0xa1d1937eu, 0x38d8c2c4u, 0x4fdff252u, 0xd1bb67f1u, 0xa6bc5767u, 0x3fb506ddu, 0x48b2364bu,
    0xd80d2bdau, 0xaf0a1b4cu, 0x36034af6u, 0x41047a60u, 0xdf60efc3u, 0xa867df55u, 0x316e8eefu, 0x4669be79u,
    0xcb61b38cu, 0xbc66831au, 0x256fd2a0u, 0x5268e236u, 0xcc0c7795u, 0xbb0b4703u, 0x220216b9u, 0x5505262fu,
    0xc5ba3bbeu, 0xb2bd0b28u, 0x2bb45a92u, 0x5cb36a04u, 0xc2d7ffa7u, 0xb5d0cf31u, 0x2cd99e8bu, 0x5bdeae1du,
    0x9b64c2b0u, 0xec63f226u, 0x756aa39cu, 0x026d930au, 0x9c0906a9u, 0xeb0e363fu, 0x72076785u, 0x05005713u,
    0x95bf4a82u, 0xe2b87a14u, 0x7bb12baeu, 0x0cb61b38u, 0x92d28e9bu, 0xe5d5be0du, 0x7cdcefb7u, 0x0bdbdf21u,
    0x86d3d2d4u, 0xf1d4e242u, 0x68ddb3f8u, 0x1fda836eu, 0x81be16cdu, 0xf6b9265bu, 0x6fb077e1u, 0x18b74777u,
    0x88085ae6u, 0xff0f6a70u, 0x66063bcau, 0x11010b5cu, 0x8f659effu, 0xf862ae69u, 0x616bffd3u, 0x166ccf45u,
    0xa00ae278u, 0xd70dd2eeu, 0x4e048354u, 0x3903b3c2u, 0xa7672661u, 0xd06016f7u, 0x4969474du, 0x3e6e77dbu,
    0xaed16a4au, 0xd9d65adcu, 0x40df0b66u, 0x37d83bf0u, 0xa9bcae53u, 0xdebb9ec5u, 0x47b2cf7fu, 0x30b5ffe9u,
    0xbdbdf21cu, 0xcabac28au, 0x53b39330u, 0x24b4a3a6u, 0xbad03605u, 0xcdd70693u, 0x54de5729u, 0x23d967bfu,
    0xb3667a2eu, 0xc4614ab8u, 0x5d681b02u, 0x2a6f2b94u, 0xb40bbe37u, 0xc30c8ea1u, 0x5a05df1bu, 0x2d02ef8du
};

/* Exact UTF-8 CRC32 matching talisman/hash/crc32.js (including exact surrogate encoding & signed int32) */
static JSValue js_yg_talisman_crc32(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    const uint16_t *u16;
    size_t len = 0, i = 0;
    uint32_t C = 0xffffffffu;
    (void)this_val;

    if (argc < 1 || !JS_IsString(argv[0]))
        return JS_UNDEFINED;
    u16 = JS_ToCStringLenUTF16(ctx, &len, argv[0]);
    if (!u16)
        return JS_EXCEPTION;

    while (i < len) {
        uint32_t c = (uint32_t)u16[i++];
        if (c < 0x80u) {
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ c) & 0xffu];
        } else if (c < 0x800u) {
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (192u | ((c >> 6) & 31u))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | (c & 63u))) & 0xffu];
        } else if (c >= 0xd800u && c < 0xe000u) {
            uint32_t d = (i < len) ? ((uint32_t)u16[i++] & 1023u) : 0u;
            c = (c & 1023u) + 64u;
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (240u | ((c >> 8) & 7u))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | ((c >> 2) & 63u))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | ((d >> 6) & 15u) | ((c & 3u) << 4))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | (d & 63u))) & 0xffu];
        } else {
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (224u | ((c >> 12) & 15u))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | ((c >> 6) & 63u))) & 0xffu];
            C = (C >> 8) ^ YG_CRC32_TABLE[(C ^ (128u | (c & 63u))) & 0xffu];
        }
    }
    JS_FreeCStringUTF16(ctx, u16);
    return JS_NewInt32(ctx, (int32_t)(C ^ 0xffffffffu));
}

/* Soundex & Refined Soundex matching talisman/phonetics/soundex.js for ASCII strings */
static const char YG_SOUNDEX_MAP[26] = {
    /* A B C D E F G H I J K L M N O P Q R S T U V W X Y Z */
      '0','1','2','3','0','1','2','D','0','2','2','4','5','5',
      '0','1','2','6','2','3','0','1','D','2','0','2'
};

static const char YG_REFINED_SOUNDEX_MAP[26] = {
    /* A B C D E F G H I J K L M N O P Q R S T U V W X Y Z */
      '0','1','3','6','0','2','4','D','0','4','3','7','8','8',
      '0','1','5','9','3','6','0','2','D','5','0','5'
};

static JSValue js_yg_talisman_soundex(JSContext *ctx, JSValueConst this_val,
                                      int argc, JSValueConst *argv)
{
    int refined = 0;
    const uint16_t *u16;
    size_t len = 0, i;
    (void)this_val;

    if (argc < 1 || !JS_IsString(argv[0]))
        return JS_UNDEFINED;
    if (argc >= 2 && !JS_IsUndefined(argv[1])) {
        int b = JS_ToBool(ctx, argv[1]);
        if (b < 0) return JS_EXCEPTION;
        refined = b;
    }

    u16 = JS_ToCStringLenUTF16(ctx, &len, argv[0]);
    if (!u16)
        return JS_EXCEPTION;

    /* Fall back to JS lodash/deburr if any non-ASCII code unit is present. */
    for (i = 0; i < len; i++) {
        if (u16[i] >= 128) {
            JS_FreeCStringUTF16(ctx, u16);
            return JS_UNDEFINED;
        }
    }

    if (!refined) {
        char out[4] = {'0', '0', '0', '0'};
        size_t out_len = 0;
        char first_code = 0;
        char prev_tail = 0;
        int saw_first = 0, tail_started = 0;

        for (i = 0; i < len; i++) {
            uint16_t ch = u16[i];
            int idx;
            char code;
            if (ch >= 'a' && ch <= 'z') ch = (uint16_t)(ch - 32);
            if (ch < 'A' || ch > 'Z') continue;
            idx = (int)(ch - 'A');
            code = YG_SOUNDEX_MAP[idx];
            if (!saw_first) {
                saw_first = 1;
                out[out_len++] = (char)ch;
                first_code = code;
                continue;
            }
            if (code == 'D')
                continue;
            /* Squeeze consecutive equal codes in tail */
            if (tail_started && code == prev_tail)
                continue;
            prev_tail = code;
            if (!tail_started) {
                tail_started = 1;
                /* Drop first tail code if equal to firstLetter's code */
                if (code == first_code)
                    continue;
            }
            if (code != '0' && out_len < 4)
                out[out_len++] = code;
        }
        JS_FreeCStringUTF16(ctx, u16);
        return JS_NewStringLen(ctx, out, 4);
    } else {
        char stack_buf[128];
        char *buf = stack_buf;
        size_t out_len = 0;
        char prev = 0;
        int saw_first = 0;

        if (len + 2 > sizeof(stack_buf)) {
            buf = (char *)malloc(len + 2);
            if (!buf) {
                JS_FreeCStringUTF16(ctx, u16);
                return JS_ThrowOutOfMemory(ctx);
            }
        }
        for (i = 0; i < len; i++) {
            uint16_t ch = u16[i];
            int idx;
            char code;
            if (ch >= 'a' && ch <= 'z') ch = (uint16_t)(ch - 32);
            if (ch < 'A' || ch > 'Z') continue;
            idx = (int)(ch - 'A');
            code = YG_REFINED_SOUNDEX_MAP[idx];
            if (!saw_first) {
                saw_first = 1;
                buf[out_len++] = (char)ch;
            }
            if (code == 'D')
                continue;
            if (code != prev) {
                buf[out_len++] = code;
                prev = code;
            }
        }
        JS_FreeCStringUTF16(ctx, u16);
        {
            JSValue s = JS_NewStringLen(ctx, buf, out_len);
            if (buf != stack_buf) free(buf);
            return s;
        }
    }
}

/* =========================================================================
   3. Graphology C99 Kernels
   ========================================================================= */

/* --- 3A. ForceAtlas2 (exact parity with graphology-layout-forceatlas2/iterate.js) --- */
enum {
    FA2_NODE_X = 0,
    FA2_NODE_Y = 1,
    FA2_NODE_DX = 2,
    FA2_NODE_DY = 3,
    FA2_NODE_OLD_DX = 4,
    FA2_NODE_OLD_DY = 5,
    FA2_NODE_MASS = 6,
    FA2_NODE_CONVERGENCE = 7,
    FA2_NODE_SIZE = 8,
    FA2_NODE_FIXED = 9,
    FA2_PPN = 10,

    FA2_EDGE_SOURCE = 0,
    FA2_EDGE_TARGET = 1,
    FA2_EDGE_WEIGHT = 2,
    FA2_PPE = 3,

    FA2_REG_NODE = 0,
    FA2_REG_CX = 1,
    FA2_REG_CY = 2,
    FA2_REG_SIZE = 3,
    FA2_REG_NEXT_SIB = 4,
    FA2_REG_FIRST_CHILD = 5,
    FA2_REG_MASS = 6,
    FA2_REG_MCX = 7,
    FA2_REG_MCY = 8,
    FA2_PPR = 9
};

static int fa2_ensure_regions(double **regs, size_t *cap, size_t need_regions)
{
    if (need_regions <= *cap)
        return 1;
    {
        size_t nc = (*cap == 0) ? 64 : (*cap * 2);
        while (nc < need_regions)
            nc *= 2;
        if (nc > ((size_t)1 << 24))
            return 0;
        {
            double *nr = (double *)realloc(*regs, nc * FA2_PPR * sizeof(double));
            if (!nr)
                return 0;
            *regs = nr;
            *cap = nc;
            return 1;
        }
    }
}

static JSValue js_yg_graphology_fa2_iterate(JSContext *ctx, JSValueConst this_val,
                                            int argc, JSValueConst *argv)
{
    int64_t order64 = 0, edge_count64 = 0, iterations64 = 1, iter;
    int lin_log = 0, outbound_att = 0, adjust_sizes = 0, strong_gravity = 0, barnes_hut = 0;
    double edge_weight_inf = 1.0, scaling_ratio = 1.0, gravity = 1.0, slow_down = 1.0, bh_theta = 0.5;
    YgTypedView nm_v, em_v;
    float *nm;
    const float *em;
    size_t order, nm_len, edge_count, em_len, e, n;
    double *regions = NULL;
    size_t reg_cap = 0;
    double theta_sq;
    (void)this_val;

    if (argc < 5 || !JS_IsObject(argv[4]))
        return JS_FALSE;

    /* Coerce ALL scalar & settings arguments FIRST before reading TypedArray pointers. */
    if (JS_ToInt64(ctx, &order64, argv[2]) || JS_ToInt64(ctx, &edge_count64, argv[3]))
        return JS_EXCEPTION;
    if (argc >= 6 && !JS_IsUndefined(argv[5])) {
        if (JS_ToInt64(ctx, &iterations64, argv[5]))
            return JS_EXCEPTION;
    }
    if (yg_get_prop_bool(ctx, argv[4], "linLogMode", 0, &lin_log) < 0 ||
        yg_get_prop_bool(ctx, argv[4], "outboundAttractionDistribution", 0, &outbound_att) < 0 ||
        yg_get_prop_bool(ctx, argv[4], "adjustSizes", 0, &adjust_sizes) < 0 ||
        yg_get_prop_bool(ctx, argv[4], "strongGravityMode", 0, &strong_gravity) < 0 ||
        yg_get_prop_bool(ctx, argv[4], "barnesHutOptimize", 0, &barnes_hut) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "edgeWeightInfluence", 1.0, &edge_weight_inf) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "scalingRatio", 1.0, &scaling_ratio) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "gravity", 1.0, &gravity) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "slowDown", 1.0, &slow_down) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "barnesHutTheta", 0.5, &bh_theta) < 0)
        return JS_EXCEPTION;

    if (order64 < 0 || edge_count64 < 0 || iterations64 <= 0)
        return JS_FALSE;
    if (isnan(edge_weight_inf) || isnan(scaling_ratio) || isnan(gravity) ||
        isnan(slow_down) || isnan(bh_theta) || scaling_ratio == 0.0 || slow_down == 0.0)
        return JS_FALSE;

    if (!yg_get_typed_view(ctx, argv[0], &nm_v) || nm_v.type != JS_TYPED_ARRAY_FLOAT32 ||
        !yg_get_typed_view(ctx, argv[1], &em_v) || em_v.type != JS_TYPED_ARRAY_FLOAT32 ||
        yg_views_overlap(&nm_v, &em_v))
        return JS_FALSE;

    order = (size_t)order64;
    edge_count = (size_t)edge_count64;
    if (order > 0x0fffffffu / FA2_PPN || edge_count > 0x0fffffffu / FA2_PPE)
        return JS_FALSE;
    nm_len = order * FA2_PPN;
    em_len = edge_count * FA2_PPE;
    if (nm_v.len < nm_len || em_v.len < em_len)
        return JS_FALSE;
    if (order == 0)
        return JS_TRUE;

    nm = (float *)nm_v.ptr;
    em = (const float *)em_v.ptr;

    /* Validate all edge endpoints upfront in double BEFORE casting to size_t
       so out-of-range floats (e.g. 1e30f) cannot trigger float-to-size_t UB. */
    for (e = 0; e < em_len; e += FA2_PPE) {
        float s_f = em[e + FA2_EDGE_SOURCE];
        float t_f = em[e + FA2_EDGE_TARGET];
        if (!isfinite(s_f) || !isfinite(t_f) || s_f < 0.0f || t_f < 0.0f ||
            floorf(s_f) != s_f || floorf(t_f) != t_f ||
            nm_len < FA2_PPN ||
            (double)s_f > (double)(nm_len - FA2_PPN) ||
            (double)t_f > (double)(nm_len - FA2_PPN))
            return JS_FALSE;
        {
            size_t n1 = (size_t)s_f;
            size_t n2 = (size_t)t_f;
            if (n1 > nm_len - FA2_PPN || n2 > nm_len - FA2_PPN)
                return JS_FALSE;
        }
    }

    theta_sq = bh_theta * bh_theta;

    for (iter = 0; iter < iterations64; iter++) {
        double outbound_comp = 1.0;

        if (qjs_rt_is_interrupted(ctx)) {
            free(regions);
            return JS_ThrowInternalError(ctx, "interrupted");
        }

        /* 1) Initialize step deltas */
        for (n = 0; n < nm_len; n += FA2_PPN) {
            nm[n + FA2_NODE_OLD_DX] = nm[n + FA2_NODE_DX];
            nm[n + FA2_NODE_OLD_DY] = nm[n + FA2_NODE_DY];
            nm[n + FA2_NODE_DX] = 0.0f;
            nm[n + FA2_NODE_DY] = 0.0f;
        }

        if (outbound_att) {
            double sum_m = 0.0;
            for (n = 0; n < nm_len; n += FA2_PPN)
                sum_m += (double)nm[n + FA2_NODE_MASS];
            outbound_comp = sum_m / (double)order;
        }

        /* 1.bis + 2) Repulsion */
        if (barnes_hut) {
            double min_x = INFINITY, max_x = -INFINITY, min_y = INFINITY, max_y = -INFINITY;
            double dx_b, dy_b;
            size_t l = 1;

            for (n = 0; n < nm_len; n += FA2_PPN) {
                double x = (double)nm[n + FA2_NODE_X];
                double y = (double)nm[n + FA2_NODE_Y];
                if (x < min_x) min_x = x;
                if (x > max_x) max_x = x;
                if (y < min_y) min_y = y;
                if (y > max_y) max_y = y;
            }
            if (!isfinite(min_x) || !isfinite(max_x) || !isfinite(min_y) || !isfinite(max_y)) {
                free(regions);
                return JS_FALSE;
            }

            dx_b = max_x - min_x;
            dy_b = max_y - min_y;
            if (dx_b > dy_b) {
                min_y -= (dx_b - dy_b) / 2.0;
                max_y = min_y + dx_b;
            } else {
                min_x -= (dy_b - dx_b) / 2.0;
                max_x = min_x + dy_b;
            }

            if (!fa2_ensure_regions(&regions, &reg_cap, order * 4 + 16)) {
                free(regions);
                return JS_ThrowOutOfMemory(ctx);
            }

            regions[FA2_REG_NODE] = -1.0;
            regions[FA2_REG_CX] = (min_x + max_x) / 2.0;
            regions[FA2_REG_CY] = (min_y + max_y) / 2.0;
            regions[FA2_REG_SIZE] = (max_x - min_x > max_y - min_y) ? (max_x - min_x) : (max_y - min_y);
            regions[FA2_REG_NEXT_SIB] = -1.0;
            regions[FA2_REG_FIRST_CHILD] = -1.0;
            regions[FA2_REG_MASS] = 0.0;
            regions[FA2_REG_MCX] = 0.0;
            regions[FA2_REG_MCY] = 0.0;

            for (n = 0; n < nm_len; n += FA2_PPN) {
                int64_t r = 0;
                int sub_attempts = 3;
                size_t guard = 0;
                double nx = (double)nm[n + FA2_NODE_X];
                double ny = (double)nm[n + FA2_NODE_Y];
                double nmass = (double)nm[n + FA2_NODE_MASS];

                while (guard++ < order + 64) {
                    int64_t fc = (int64_t)regions[r + FA2_REG_FIRST_CHILD];
                    if (fc >= 0) {
                        int64_t q;
                        double rmass, denom;
                        if (nx < regions[r + FA2_REG_CX]) {
                            q = (ny < regions[r + FA2_REG_CY]) ? fc : (fc + FA2_PPR);
                        } else {
                            q = (ny < regions[r + FA2_REG_CY]) ? (fc + FA2_PPR * 2) : (fc + FA2_PPR * 3);
                        }
                        rmass = regions[r + FA2_REG_MASS];
                        denom = rmass + nmass;
                        if (denom != 0.0) {
                            regions[r + FA2_REG_MCX] = (regions[r + FA2_REG_MCX] * rmass + nx * nmass) / denom;
                            regions[r + FA2_REG_MCY] = (regions[r + FA2_REG_MCY] * rmass + ny * nmass) / denom;
                        }
                        regions[r + FA2_REG_MASS] = denom;
                        r = q;
                        continue;
                    } else {
                        int64_t rnode = (int64_t)regions[r + FA2_REG_NODE];
                        if (rnode < 0) {
                            regions[r + FA2_REG_NODE] = (double)n;
                            break;
                        } else {
                            double w = regions[r + FA2_REG_SIZE] / 2.0;
                            double rcx = regions[r + FA2_REG_CX];
                            double rcy = regions[r + FA2_REG_CY];
                            double rn_sib = regions[r + FA2_REG_NEXT_SIB];
                            int64_t g, q, q2;

                            if (!fa2_ensure_regions(&regions, &reg_cap, l + 4)) {
                                free(regions);
                                return JS_ThrowOutOfMemory(ctx);
                            }

                            g = (int64_t)(l * FA2_PPR);
                            regions[r + FA2_REG_FIRST_CHILD] = (double)g;

                            /* Top Left */
                            regions[g + FA2_REG_NODE] = -1.0;
                            regions[g + FA2_REG_CX] = rcx - w;
                            regions[g + FA2_REG_CY] = rcy - w;
                            regions[g + FA2_REG_SIZE] = w;
                            regions[g + FA2_REG_NEXT_SIB] = (double)(g + FA2_PPR);
                            regions[g + FA2_REG_FIRST_CHILD] = -1.0;
                            regions[g + FA2_REG_MASS] = 0.0;
                            regions[g + FA2_REG_MCX] = 0.0;
                            regions[g + FA2_REG_MCY] = 0.0;

                            /* Bottom Left */
                            g += FA2_PPR;
                            regions[g + FA2_REG_NODE] = -1.0;
                            regions[g + FA2_REG_CX] = rcx - w;
                            regions[g + FA2_REG_CY] = rcy + w;
                            regions[g + FA2_REG_SIZE] = w;
                            regions[g + FA2_REG_NEXT_SIB] = (double)(g + FA2_PPR);
                            regions[g + FA2_REG_FIRST_CHILD] = -1.0;
                            regions[g + FA2_REG_MASS] = 0.0;
                            regions[g + FA2_REG_MCX] = 0.0;
                            regions[g + FA2_REG_MCY] = 0.0;

                            /* Top Right */
                            g += FA2_PPR;
                            regions[g + FA2_REG_NODE] = -1.0;
                            regions[g + FA2_REG_CX] = rcx + w;
                            regions[g + FA2_REG_CY] = rcy - w;
                            regions[g + FA2_REG_SIZE] = w;
                            regions[g + FA2_REG_NEXT_SIB] = (double)(g + FA2_PPR);
                            regions[g + FA2_REG_FIRST_CHILD] = -1.0;
                            regions[g + FA2_REG_MASS] = 0.0;
                            regions[g + FA2_REG_MCX] = 0.0;
                            regions[g + FA2_REG_MCY] = 0.0;

                            /* Bottom Right */
                            g += FA2_PPR;
                            regions[g + FA2_REG_NODE] = -1.0;
                            regions[g + FA2_REG_CX] = rcx + w;
                            regions[g + FA2_REG_CY] = rcy + w;
                            regions[g + FA2_REG_SIZE] = w;
                            regions[g + FA2_REG_NEXT_SIB] = rn_sib;
                            regions[g + FA2_REG_FIRST_CHILD] = -1.0;
                            regions[g + FA2_REG_MASS] = 0.0;
                            regions[g + FA2_REG_MCX] = 0.0;
                            regions[g + FA2_REG_MCY] = 0.0;

                            l += 4;
                            fc = (int64_t)regions[r + FA2_REG_FIRST_CHILD];

                            if ((double)nm[rnode + FA2_NODE_X] < rcx) {
                                q = ((double)nm[rnode + FA2_NODE_Y] < rcy) ? fc : (fc + FA2_PPR);
                            } else {
                                q = ((double)nm[rnode + FA2_NODE_Y] < rcy) ? (fc + FA2_PPR * 2) : (fc + FA2_PPR * 3);
                            }

                            regions[r + FA2_REG_MASS] = (double)nm[rnode + FA2_NODE_MASS];
                            regions[r + FA2_REG_MCX] = (double)nm[rnode + FA2_NODE_X];
                            regions[r + FA2_REG_MCY] = (double)nm[rnode + FA2_NODE_Y];
                            regions[q + FA2_REG_NODE] = (double)rnode;
                            regions[r + FA2_REG_NODE] = -1.0;

                            if (nx < rcx) {
                                q2 = (ny < rcy) ? fc : (fc + FA2_PPR);
                            } else {
                                q2 = (ny < rcy) ? (fc + FA2_PPR * 2) : (fc + FA2_PPR * 3);
                            }

                            if (q == q2) {
                                if (sub_attempts--) {
                                    r = q;
                                    continue;
                                } else {
                                    break;
                                }
                            }
                            regions[q2 + FA2_REG_NODE] = (double)n;
                            break;
                        }
                    }
                }
            }

            /* Barnes-Hut repulsion walk */
            for (n = 0; n < nm_len; n += FA2_PPN) {
                int64_t r = 0;
                size_t steps = 0, max_steps = l * 2 + 4;
                double nx = (double)nm[n + FA2_NODE_X];
                double ny = (double)nm[n + FA2_NODE_Y];
                double nmass = (double)nm[n + FA2_NODE_MASS];

                while (r >= 0 && steps++ < max_steps) {
                    int64_t fc = (int64_t)regions[r + FA2_REG_FIRST_CHILD];
                    if (fc >= 0) {
                        double x_dist = nx - regions[r + FA2_REG_MCX];
                        double y_dist = ny - regions[r + FA2_REG_MCY];
                        double dist2 = x_dist * x_dist + y_dist * y_dist;
                        double s = regions[r + FA2_REG_SIZE];
                        if (dist2 > 0.0 && (4.0 * s * s) / dist2 < theta_sq) {
                            double factor = (scaling_ratio * nmass * regions[r + FA2_REG_MASS]) / dist2;
                            nm[n + FA2_NODE_DX] = (float)((double)nm[n + FA2_NODE_DX] + x_dist * factor);
                            nm[n + FA2_NODE_DY] = (float)((double)nm[n + FA2_NODE_DY] + y_dist * factor);
                            r = (int64_t)regions[r + FA2_REG_NEXT_SIB];
                        } else {
                            r = fc;
                        }
                    } else {
                        int64_t rn = (int64_t)regions[r + FA2_REG_NODE];
                        if (rn >= 0 && (size_t)rn != n) {
                            double x_dist = nx - (double)nm[rn + FA2_NODE_X];
                            double y_dist = ny - (double)nm[rn + FA2_NODE_Y];
                            double dist2 = x_dist * x_dist + y_dist * y_dist;
                            if (dist2 > 0.0) {
                                double factor = (scaling_ratio * nmass * (double)nm[rn + FA2_NODE_MASS]) / dist2;
                                nm[n + FA2_NODE_DX] = (float)((double)nm[n + FA2_NODE_DX] + x_dist * factor);
                                nm[n + FA2_NODE_DY] = (float)((double)nm[n + FA2_NODE_DY] + y_dist * factor);
                            }
                        }
                        r = (int64_t)regions[r + FA2_REG_NEXT_SIB];
                    }
                }
            }
        } else {
            /* Direct O(N^2) pairwise repulsion */
            size_t n1, n2, n1_idx = 0;
            for (n1 = 0; n1 < nm_len; n1 += FA2_PPN, n1_idx++) {
                double x1, y1, m1, s1;
                if ((n1_idx & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                    free(regions);
                    return JS_ThrowInternalError(ctx, "interrupted");
                }
                x1 = (double)nm[n1 + FA2_NODE_X];
                y1 = (double)nm[n1 + FA2_NODE_Y];
                m1 = (double)nm[n1 + FA2_NODE_MASS];
                s1 = (double)nm[n1 + FA2_NODE_SIZE];
                for (n2 = 0; n2 < n1; n2 += FA2_PPN) {
                    double x_dist = x1 - (double)nm[n2 + FA2_NODE_X];
                    double y_dist = y1 - (double)nm[n2 + FA2_NODE_Y];
                    double dist, factor = 0.0;
                    if (adjust_sizes) {
                        dist = sqrt(x_dist * x_dist + y_dist * y_dist) - s1 - (double)nm[n2 + FA2_NODE_SIZE];
                        if (dist > 0.0) {
                            factor = (scaling_ratio * m1 * (double)nm[n2 + FA2_NODE_MASS]) / dist / dist;
                        } else if (dist < 0.0) {
                            factor = 100.0 * scaling_ratio * m1 * (double)nm[n2 + FA2_NODE_MASS];
                        }
                    } else {
                        dist = sqrt(x_dist * x_dist + y_dist * y_dist);
                        if (dist > 0.0) {
                            factor = (scaling_ratio * m1 * (double)nm[n2 + FA2_NODE_MASS]) / dist / dist;
                        }
                    }
                    if (factor != 0.0) {
                        nm[n1 + FA2_NODE_DX] = (float)((double)nm[n1 + FA2_NODE_DX] + x_dist * factor);
                        nm[n1 + FA2_NODE_DY] = (float)((double)nm[n1 + FA2_NODE_DY] + y_dist * factor);
                        nm[n2 + FA2_NODE_DX] = (float)((double)nm[n2 + FA2_NODE_DX] - x_dist * factor);
                        nm[n2 + FA2_NODE_DY] = (float)((double)nm[n2 + FA2_NODE_DY] - y_dist * factor);
                    }
                }
            }
        }

        /* 3) Gravity */
        {
            double g = gravity / scaling_ratio;
            for (n = 0; n < nm_len; n += FA2_PPN) {
                double x_dist = (double)nm[n + FA2_NODE_X];
                double y_dist = (double)nm[n + FA2_NODE_Y];
                double dist = sqrt(x_dist * x_dist + y_dist * y_dist);
                double factor = 0.0;
                if (dist > 0.0) {
                    if (strong_gravity)
                        factor = scaling_ratio * (double)nm[n + FA2_NODE_MASS] * g;
                    else
                        factor = (scaling_ratio * (double)nm[n + FA2_NODE_MASS] * g) / dist;
                }
                nm[n + FA2_NODE_DX] = (float)((double)nm[n + FA2_NODE_DX] - x_dist * factor);
                nm[n + FA2_NODE_DY] = (float)((double)nm[n + FA2_NODE_DY] - y_dist * factor);
            }
        }

        /* 4) Attraction */
        {
            double att_coeff = outbound_att ? outbound_comp : 1.0;
            for (e = 0; e < em_len; e += FA2_PPE) {
                size_t n1 = (size_t)em[e + FA2_EDGE_SOURCE];
                size_t n2 = (size_t)em[e + FA2_EDGE_TARGET];
                double w = (double)em[e + FA2_EDGE_WEIGHT];
                double ewc = (edge_weight_inf == 1.0) ? w : (edge_weight_inf == 0.0 ? 1.0 : pow(w, edge_weight_inf));
                double x_dist = (double)nm[n1 + FA2_NODE_X] - (double)nm[n2 + FA2_NODE_X];
                double y_dist = (double)nm[n1 + FA2_NODE_Y] - (double)nm[n2 + FA2_NODE_Y];
                double dist, factor = 0.0;

                if (adjust_sizes) {
                    dist = sqrt(x_dist * x_dist + y_dist * y_dist) -
                           (double)nm[n1 + FA2_NODE_SIZE] - (double)nm[n2 + FA2_NODE_SIZE];
                    if (dist > 0.0) {
                        if (lin_log) {
                            factor = (-att_coeff * ewc * log(1.0 + dist)) / dist;
                            if (outbound_att) factor /= (double)nm[n1 + FA2_NODE_MASS];
                        } else {
                            factor = -att_coeff * ewc;
                            if (outbound_att) factor /= (double)nm[n1 + FA2_NODE_MASS];
                        }
                    }
                } else {
                    if (lin_log) {
                        dist = sqrt(x_dist * x_dist + y_dist * y_dist);
                        if (dist > 0.0) {
                            factor = (-att_coeff * ewc * log(1.0 + dist)) / dist;
                            if (outbound_att) factor /= (double)nm[n1 + FA2_NODE_MASS];
                        }
                    } else {
                        dist = 1.0;
                        factor = -att_coeff * ewc;
                        if (outbound_att) factor /= (double)nm[n1 + FA2_NODE_MASS];
                    }
                }

                if (dist > 0.0) {
                    nm[n1 + FA2_NODE_DX] = (float)((double)nm[n1 + FA2_NODE_DX] + x_dist * factor);
                    nm[n1 + FA2_NODE_DY] = (float)((double)nm[n1 + FA2_NODE_DY] + y_dist * factor);
                    nm[n2 + FA2_NODE_DX] = (float)((double)nm[n2 + FA2_NODE_DX] - x_dist * factor);
                    nm[n2 + FA2_NODE_DY] = (float)((double)nm[n2 + FA2_NODE_DY] - y_dist * factor);
                }
            }
        }

        /* 5) Apply forces */
        if (adjust_sizes) {
            for (n = 0; n < nm_len; n += FA2_PPN) {
                if (nm[n + FA2_NODE_FIXED] != 1.0f) {
                    double dx = (double)nm[n + FA2_NODE_DX];
                    double dy = (double)nm[n + FA2_NODE_DY];
                    double force = sqrt(dx * dx + dy * dy);
                    double odx, ody, swinging, traction, nodespeed;
                    if (force > 10.0) {
                        dx = (dx * 10.0) / force;
                        dy = (dy * 10.0) / force;
                        nm[n + FA2_NODE_DX] = (float)dx;
                        nm[n + FA2_NODE_DY] = (float)dy;
                        dx = (double)nm[n + FA2_NODE_DX];
                        dy = (double)nm[n + FA2_NODE_DY];
                    }
                    odx = (double)nm[n + FA2_NODE_OLD_DX];
                    ody = (double)nm[n + FA2_NODE_OLD_DY];
                    swinging = (double)nm[n + FA2_NODE_MASS] *
                               sqrt((odx - dx) * (odx - dx) + (ody - dy) * (ody - dy));
                    traction = sqrt((odx + dx) * (odx + dx) + (ody + dy) * (ody + dy)) / 2.0;
                    nodespeed = (0.1 * log(1.0 + traction)) / (1.0 + sqrt(swinging));
                    nm[n + FA2_NODE_X] = (float)((double)nm[n + FA2_NODE_X] + dx * (nodespeed / slow_down));
                    nm[n + FA2_NODE_Y] = (float)((double)nm[n + FA2_NODE_Y] + dy * (nodespeed / slow_down));
                }
            }
        } else {
            for (n = 0; n < nm_len; n += FA2_PPN) {
                if (nm[n + FA2_NODE_FIXED] != 1.0f) {
                    double dx = (double)nm[n + FA2_NODE_DX];
                    double dy = (double)nm[n + FA2_NODE_DY];
                    double odx = (double)nm[n + FA2_NODE_OLD_DX];
                    double ody = (double)nm[n + FA2_NODE_OLD_DY];
                    double swinging = (double)nm[n + FA2_NODE_MASS] *
                                      sqrt((odx - dx) * (odx - dx) + (ody - dy) * (ody - dy));
                    double traction = sqrt((odx + dx) * (odx + dx) + (ody + dy) * (ody + dy)) / 2.0;
                    double sq_sw = 1.0 + sqrt(swinging);
                    double nodespeed = ((double)nm[n + FA2_NODE_CONVERGENCE] * log(1.0 + traction)) / sq_sw;
                    double conv = sqrt((nodespeed * (dx * dx + dy * dy)) / sq_sw);
                    if (conv > 1.0) conv = 1.0;
                    nm[n + FA2_NODE_CONVERGENCE] = (float)conv;
                    nm[n + FA2_NODE_X] = (float)((double)nm[n + FA2_NODE_X] + dx * (nodespeed / slow_down));
                    nm[n + FA2_NODE_Y] = (float)((double)nm[n + FA2_NODE_Y] + dy * (nodespeed / slow_down));
                }
            }
        }
    }

    free(regions);
    return JS_TRUE;
}

/* --- 3B. Force Layout (exact parity with graphology-layout-force/iterate.js) ---
   NodeMatrix: Float64Array of length order * 5: [x, y, dx, dy, fixed]
   EdgeMatrix: Uint32Array of length edgeCount * 2: [srcIdx, tgtIdx] */
static JSValue js_yg_graphology_force_iterate(JSContext *ctx, JSValueConst this_val,
                                              int argc, JSValueConst *argv)
{
    int64_t order64 = 0, edge_count64 = 0, iterations64 = 1, iter;
    double attraction = 0.0005, repulsion = 0.1, gravity = 0.0001, inertia = 0.6, max_move = 200.0;
    YgTypedView nm_v, em_v;
    double *nm;
    const uint32_t *em;
    size_t order, edge_count, i, j, e;
    (void)this_val;

    if (argc < 5 || !JS_IsObject(argv[4]))
        return JS_FALSE;

    if (JS_ToInt64(ctx, &order64, argv[2]) || JS_ToInt64(ctx, &edge_count64, argv[3]))
        return JS_EXCEPTION;
    if (argc >= 6 && !JS_IsUndefined(argv[5])) {
        if (JS_ToInt64(ctx, &iterations64, argv[5]))
            return JS_EXCEPTION;
    }
    if (yg_get_prop_f64(ctx, argv[4], "attraction", 0.0005, &attraction) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "repulsion", 0.1, &repulsion) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "gravity", 0.0001, &gravity) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "inertia", 0.6, &inertia) < 0 ||
        yg_get_prop_f64(ctx, argv[4], "maxMove", 200.0, &max_move) < 0)
        return JS_EXCEPTION;

    if (order64 < 0 || edge_count64 < 0 || iterations64 <= 0)
        return JS_FALSE;
    if (!yg_get_typed_view(ctx, argv[0], &nm_v) || nm_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[1], &em_v) || em_v.type != JS_TYPED_ARRAY_UINT32 ||
        yg_views_overlap(&nm_v, &em_v))
        return JS_FALSE;

    order = (size_t)order64;
    edge_count = (size_t)edge_count64;
    if (order > 0x0fffffffu / 5u || edge_count > 0x0fffffffu / 2u)
        return JS_FALSE;
    if (nm_v.len < order * 5u || em_v.len < edge_count * 2u)
        return JS_FALSE;
    if (order == 0)
        return JS_TRUE;

    nm = (double *)nm_v.ptr;
    em = (const uint32_t *)em_v.ptr;

    for (e = 0; e < edge_count; e++) {
        if (em[e * 2] >= order || em[e * 2 + 1] >= order)
            return JS_FALSE;
    }

    for (iter = 0; iter < iterations64; iter++) {
        if (qjs_rt_is_interrupted(ctx))
            return JS_ThrowInternalError(ctx, "interrupted");
        /* Inertia */
        for (i = 0; i < order; i++) {
            nm[i * 5 + 2] *= inertia;
            nm[i * 5 + 3] *= inertia;
        }
        /* Pairwise repulsion */
        if (repulsion != 0.0) {
            for (i = 0; i < order; i++) {
                double x1, y1, dx1, dy1;
                if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx))
                    return JS_ThrowInternalError(ctx, "interrupted");
                x1 = nm[i * 5 + 0];
                y1 = nm[i * 5 + 1];
                dx1 = nm[i * 5 + 2];
                dy1 = nm[i * 5 + 3];
                for (j = i + 1; j < order; j++) {
                    double dx = nm[j * 5 + 0] - x1;
                    double dy = nm[j * 5 + 1] - y1;
                    double dist = sqrt(dx * dx + dy * dy);
                    if (dist == 0.0) dist = 1.0;
                    {
                        double rx = (repulsion / dist) * dx;
                        double ry = (repulsion / dist) * dy;
                        dx1 -= rx;
                        dy1 -= ry;
                        nm[j * 5 + 2] += rx;
                        nm[j * 5 + 3] += ry;
                    }
                }
                nm[i * 5 + 2] = dx1;
                nm[i * 5 + 3] = dy1;
            }
        }
        /* Edge attraction */
        if (attraction != 0.0) {
            for (e = 0; e < edge_count; e++) {
                size_t u = (size_t)em[e * 2];
                size_t v = (size_t)em[e * 2 + 1];
                double dx = nm[v * 5 + 0] - nm[u * 5 + 0];
                double dy = nm[v * 5 + 1] - nm[u * 5 + 1];
                double dist = sqrt(dx * dx + dy * dy);
                if (dist == 0.0) dist = 1.0;
                {
                    double ax = attraction * dist * dx;
                    double ay = attraction * dist * dy;
                    nm[u * 5 + 2] += ax;
                    nm[u * 5 + 3] += ay;
                    nm[v * 5 + 2] -= ax;
                    nm[v * 5 + 3] -= ay;
                }
            }
        }
        /* Gravity */
        if (gravity != 0.0) {
            for (i = 0; i < order; i++) {
                double x = nm[i * 5 + 0], y = nm[i * 5 + 1];
                double dist = sqrt(x * x + y * y);
                if (dist == 0.0) dist = 1.0;
                nm[i * 5 + 2] -= x * gravity * dist;
                nm[i * 5 + 3] -= y * gravity * dist;
            }
        }
        /* Apply forces */
        for (i = 0; i < order; i++) {
            double dx = nm[i * 5 + 2], dy = nm[i * 5 + 3];
            double dist = sqrt(dx * dx + dy * dy);
            if (dist > max_move) {
                double scale = max_move / dist;
                dx *= scale;
                dy *= scale;
                nm[i * 5 + 2] = dx;
                nm[i * 5 + 3] = dy;
            }
            if (nm[i * 5 + 4] == 0.0) {
                nm[i * 5 + 0] += dx;
                nm[i * 5 + 1] += dy;
            }
        }
    }

    return JS_TRUE;
}

/* --- 3C. Noverlap spatial-grid collision removal (exact parity with graphology-layout-noverlap/iterate.js) --- */
typedef struct {
    uint64_t *keys;
    size_t cap;
    size_t used;
} YgU64Set;

static int yg_u64set_grow(YgU64Set *s)
{
    size_t new_cap = (s->cap == 0) ? 256 : (s->cap * 2);
    uint64_t *nk;
    size_t i, mask;
    if (new_cap > ((size_t)1 << 24))
        return 0;
    nk = (uint64_t *)calloc(new_cap, sizeof(uint64_t));
    if (!nk)
        return 0;
    mask = new_cap - 1;
    for (i = 0; i < s->cap; i++) {
        uint64_t k = s->keys[i];
        if (k != 0) {
            size_t idx = (size_t)((k * 11400714819323198485ULL) >> 32) & mask;
            while (nk[idx] != 0)
                idx = (idx + 1) & mask;
            nk[idx] = k;
        }
    }
    free(s->keys);
    s->keys = nk;
    s->cap = new_cap;
    return 1;
}

/* Returns 1 if inserted (was NOT present), 0 if already present, -1 on OOM.
   k must be non-zero (we store ((n1 + 1) << 32) | (n2 + 1)). */
static int yg_u64set_insert(YgU64Set *s, uint64_t k)
{
    size_t mask, idx;
    if (s->used * 2 >= s->cap) {
        if (!yg_u64set_grow(s))
            return -1;
    }
    mask = s->cap - 1;
    idx = (size_t)((k * 11400714819323198485ULL) >> 32) & mask;
    for (;;) {
        uint64_t cur = s->keys[idx];
        if (cur == 0) {
            s->keys[idx] = k;
            s->used++;
            return 1;
        }
        if (cur == k)
            return 0;
        idx = (idx + 1) & mask;
    }
}

static inline int64_t yg_noverlap_cell_coord(double v, double vmin, double span, size_t grid_size)
{
    double d;
    double max_c = (double)(grid_size - 1);
    if (!(span > 0.0))
        return 0;
    d = floor((double)grid_size * (v - vmin) / span);
    if (isnan(d) || d <= 0.0)
        return 0;
    if (d >= max_c)
        return (int64_t)grid_size - 1;
    return (int64_t)d;
}

/* graphologyNoverlapIterate(NodeMatrix, order, margin, ratio, expansion, speed, gridSize, maxIterations) -> bool converged */
static JSValue js_yg_graphology_noverlap_iterate(JSContext *ctx, JSValueConst this_val,
                                                 int argc, JSValueConst *argv,
                                                 int magic, JSValue *func_data)
{
    int64_t order64 = 0, grid_size64 = 20, max_iter64 = 1, iter;
    double margin = 5.0, ratio = 1.0, expansion = 1.1, speed = 3.0;
    YgTypedView nm_v;
    float *nm;
    size_t order, nm_len, grid_size, grid_len, i, j, c;
    float *dx = NULL, *dy = NULL;
    uint32_t *cell_counts = NULL, *cell_offs = NULL, *cell_cursor = NULL, *cell_items = NULL;
    size_t cell_items_cap = 0;
    YgU64Set col_set = {NULL, 0, 0};
    uint64_t *rng;
    int converged = 1;
    JSValue ret = JS_UNDEFINED;
    (void)this_val;
    (void)magic;

    if (argc < 7)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &order64, argv[1]) ||
        JS_ToFloat64(ctx, &margin, argv[2]) ||
        JS_ToFloat64(ctx, &ratio, argv[3]) ||
        JS_ToFloat64(ctx, &expansion, argv[4]) ||
        JS_ToFloat64(ctx, &speed, argv[5]) ||
        JS_ToInt64(ctx, &grid_size64, argv[6]))
        return JS_EXCEPTION;
    if (argc >= 8 && !JS_IsUndefined(argv[7])) {
        if (JS_ToInt64(ctx, &max_iter64, argv[7]))
            return JS_EXCEPTION;
    }

    if (order64 < 0 || grid_size64 < 1 || grid_size64 > 1024 || max_iter64 <= 0 ||
        !isfinite(margin) || !isfinite(ratio) || !isfinite(expansion) || !isfinite(speed) ||
        expansion <= 0.0)
        return JS_UNDEFINED;

    if (!yg_get_typed_view(ctx, argv[0], &nm_v) || nm_v.type != JS_TYPED_ARRAY_FLOAT32)
        return JS_UNDEFINED;

    order = (size_t)order64;
    if (order > 0x0fffffffu / 3u)
        return JS_UNDEFINED;
    nm_len = order * 3u;
    if (nm_v.len < nm_len)
        return JS_UNDEFINED;
    if (order <= 1)
        return JS_TRUE;

    rng = yg_get_rng_state(ctx, func_data[0]);
    if (!rng)
        return JS_UNDEFINED;

    nm = (float *)nm_v.ptr;
    grid_size = (size_t)grid_size64;
    grid_len = grid_size * grid_size;

    dx = (float *)malloc(order * sizeof(float));
    dy = (float *)malloc(order * sizeof(float));
    cell_counts = (uint32_t *)malloc(grid_len * sizeof(uint32_t));
    cell_offs = (uint32_t *)malloc((grid_len + 1) * sizeof(uint32_t));
    cell_cursor = (uint32_t *)malloc(grid_len * sizeof(uint32_t));
    if (!dx || !dy || !cell_counts || !cell_offs || !cell_cursor) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (iter = 0; iter < max_iter64; iter++) {
        double x_min = INFINITY, y_min = INFINITY, x_max = -INFINITY, y_max = -INFINITY;
        double width, height, x_center, y_center, span_x, span_y;
        size_t total_entries = 0;

        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }

        converged = 1;
        memset(dx, 0, order * sizeof(float));
        memset(dy, 0, order * sizeof(float));
        memset(cell_counts, 0, grid_len * sizeof(uint32_t));

        for (i = 0; i < nm_len; i += 3) {
            double x = (double)nm[i], y = (double)nm[i + 1];
            double sz = (double)nm[i + 2] * ratio + margin;
            if (!isfinite(x) || !isfinite(y) || !isfinite(sz)) {
                ret = JS_UNDEFINED;
                goto done;
            }
            if (x - sz < x_min) x_min = x - sz;
            if (x + sz > x_max) x_max = x + sz;
            if (y - sz < y_min) y_min = y - sz;
            if (y + sz > y_max) y_max = y + sz;
        }

        width = x_max - x_min;
        height = y_max - y_min;
        x_center = (x_min + x_max) / 2.0;
        y_center = (y_min + y_max) / 2.0;
        x_min = x_center - (expansion * width) / 2.0;
        x_max = x_center + (expansion * width) / 2.0;
        y_min = y_center - (expansion * height) / 2.0;
        y_max = y_center + (expansion * height) / 2.0;
        span_x = x_max - x_min;
        span_y = y_max - y_min;
        if (!isfinite(width) || !isfinite(height) || !isfinite(x_center) || !isfinite(y_center) ||
            !isfinite(x_min) || !isfinite(x_max) || !isfinite(y_min) || !isfinite(y_max) ||
            !isfinite(span_x) || !isfinite(span_y)) {
            ret = JS_UNDEFINED;
            goto done;
        }

        /* Pass 1: count entries per cell */
        for (i = 0; i < nm_len; i += 3) {
            double x = (double)nm[i], y = (double)nm[i + 1];
            double sz = (double)nm[i + 2] * ratio + margin;
            int64_t x0 = yg_noverlap_cell_coord(x - sz, x_min, span_x, grid_size);
            int64_t x1 = yg_noverlap_cell_coord(x + sz, x_min, span_x, grid_size);
            int64_t y0 = yg_noverlap_cell_coord(y - sz, y_min, span_y, grid_size);
            int64_t y1 = yg_noverlap_cell_coord(y + sz, y_min, span_y, grid_size);
            int64_t col, row;
            if (x1 >= x0 && y1 >= y0) {
                size_t add = (size_t)(x1 - x0 + 1) * (size_t)(y1 - y0 + 1);
                if (add > 0x0fffffffu - total_entries) {
                    ret = JS_UNDEFINED;
                    goto done;
                }
                for (col = x0; col <= x1; col++) {
                    for (row = y0; row <= y1; row++) {
                        cell_counts[(size_t)col * grid_size + (size_t)row]++;
                        total_entries++;
                    }
                }
            }
        }

        if (total_entries > cell_items_cap) {
            uint32_t *ni = (uint32_t *)realloc(cell_items, (total_entries + 1) * sizeof(uint32_t));
            if (!ni) {
                ret = JS_ThrowOutOfMemory(ctx);
                goto done;
            }
            cell_items = ni;
            cell_items_cap = total_entries + 1;
        }

        cell_offs[0] = 0;
        for (c = 0; c < grid_len; c++) {
            cell_cursor[c] = cell_offs[c];
            cell_offs[c + 1] = cell_offs[c] + cell_counts[c];
        }

        /* Pass 2: populate CSR cell lists */
        for (i = 0; i < nm_len; i += 3) {
            double x = (double)nm[i], y = (double)nm[i + 1];
            double sz = (double)nm[i + 2] * ratio + margin;
            int64_t x0 = yg_noverlap_cell_coord(x - sz, x_min, span_x, grid_size);
            int64_t x1 = yg_noverlap_cell_coord(x + sz, x_min, span_x, grid_size);
            int64_t y0 = yg_noverlap_cell_coord(y - sz, y_min, span_y, grid_size);
            int64_t y1 = yg_noverlap_cell_coord(y + sz, y_min, span_y, grid_size);
            int64_t col, row;
            for (col = x0; col <= x1; col++) {
                for (row = y0; row <= y1; row++) {
                    size_t idx = (size_t)col * grid_size + (size_t)row;
                    cell_items[cell_cursor[idx]++] = (uint32_t)i;
                }
            }
        }

        /* Reset dedup set */
        if (col_set.keys && col_set.used > 0) {
            memset(col_set.keys, 0, col_set.cap * sizeof(uint64_t));
            col_set.used = 0;
        }

        /* Compute collisions */
        for (c = 0; c < grid_len; c++) {
            uint32_t start, end;
            if ((c & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                ret = JS_ThrowInternalError(ctx, "interrupted");
                goto done;
            }
            start = cell_offs[c];
            end = cell_offs[c + 1];
            for (i = start; i < end; i++) {
                uint32_t n1 = cell_items[i];
                double x1 = (double)nm[n1], y1 = (double)nm[n1 + 1], s1 = (double)nm[n1 + 2];
                for (j = i + 1; j < end; j++) {
                    uint32_t n2 = cell_items[j];
                    double x2, y2, s2, x_dist, y_dist, dist;
                    if (grid_len > 1) {
                        uint64_t pair_key = (((uint64_t)n1 + 1ULL) << 32) | ((uint64_t)n2 + 1ULL);
                        int ins = yg_u64set_insert(&col_set, pair_key);
                        if (ins < 0) {
                            ret = JS_ThrowOutOfMemory(ctx);
                            goto done;
                        }
                        if (ins == 0)
                            continue;
                    }
                    x2 = (double)nm[n2];
                    y2 = (double)nm[n2 + 1];
                    s2 = (double)nm[n2 + 2];
                    x_dist = x2 - x1;
                    y_dist = y2 - y1;
                    dist = sqrt(x_dist * x_dist + y_dist * y_dist);
                    if (dist < s1 * ratio + margin + (s2 * ratio + margin)) {
                        uint32_t n2_idx = n2 / 3u;
                        converged = 0;
                        if (dist > 0.0) {
                            dx[n2_idx] = (float)((double)dx[n2_idx] + (x_dist / dist) * (1.0 + s1));
                            dy[n2_idx] = (float)((double)dy[n2_idx] + (y_dist / dist) * (1.0 + s1));
                        } else {
                            double jx = 0.01 * (0.5 - yg_xoshiro_f64(rng));
                            double jy = 0.01 * (0.5 - yg_xoshiro_f64(rng));
                            dx[n2_idx] = (float)((double)dx[n2_idx] + width * jx);
                            dy[n2_idx] = (float)((double)dy[n2_idx] + height * jy);
                        }
                    }
                }
            }
        }

        for (i = 0, j = 0; i < nm_len; i += 3, j++) {
            nm[i] = (float)((double)nm[i] + (double)dx[j] * 0.1 * speed);
            nm[i + 1] = (float)((double)nm[i + 1] + (double)dy[j] * 0.1 * speed);
        }

        if (converged)
            break;
    }

    ret = converged ? JS_TRUE : JS_FALSE;

done:
    free(col_set.keys);
    free(cell_items);
    free(cell_cursor);
    free(cell_offs);
    free(cell_counts);
    free(dy);
    free(dx);
    return ret;
}

/* Helper to validate a CSR graph (starts[order+1], neighbors[M]) */
static int yg_validate_csr(const YgTypedView *starts_v, const YgTypedView *neigh_v,
                           size_t order, size_t *out_edges)
{
    size_t i, j, m;
    if (starts_v->len < order + 1)
        return 0;
    if (yg_tv_get_u32(starts_v, 0) != 0)
        return 0;
    for (i = 0; i < order; i++) {
        uint32_t s0 = yg_tv_get_u32(starts_v, i);
        uint32_t s1 = yg_tv_get_u32(starts_v, i + 1);
        if (s1 < s0 || s1 > neigh_v->len)
            return 0;
    }
    m = (size_t)yg_tv_get_u32(starts_v, order);
    for (j = 0; j < m; j++) {
        if (yg_tv_get_u32(neigh_v, j) >= order)
            return 0;
    }
    *out_edges = m;
    return 1;
}

/* --- 3D. PageRank (exact parity with graphology-metrics/centrality/pagerank.js) --- */
/* graphologyPageRank(starts, outNeighbors, weights, hasWeights, outDegrees, order, alpha, maxIter, tol, outScores)
   Returns JS_TRUE if converged, JS_FALSE if failed to converge, JS_UNDEFINED on invalid args. */
static JSValue js_yg_graphology_pagerank(JSContext *ctx, JSValueConst this_val,
                                         int argc, JSValueConst *argv)
{
    int has_weights = 0;
    int64_t order64 = 0, max_iter64 = 100, iter;
    double alpha = 0.85, tol = 1e-6;
    YgTypedView starts_v, neigh_v, weights_v, deg_v, out_v;
    size_t order, m = 0, i, j, dang_cnt = 0;
    double *norm_w = NULL, *x = NULL, *x_last = NULL;
    uint32_t *dangling = NULL;
    const double *weights_ptr = NULL;
    const double *deg_ptr = NULL;
    double *out_ptr = NULL;
    double p;
    int converged = 0;
    JSValue ret = JS_UNDEFINED;
    (void)this_val;

    if (argc < 10)
        return JS_UNDEFINED;
    has_weights = JS_ToBool(ctx, argv[3]);
    if (has_weights < 0)
        return JS_EXCEPTION;
    if (JS_ToInt64(ctx, &order64, argv[5]) ||
        JS_ToFloat64(ctx, &alpha, argv[6]) ||
        JS_ToInt64(ctx, &max_iter64, argv[7]) ||
        JS_ToFloat64(ctx, &tol, argv[8]))
        return JS_EXCEPTION;
    if (order64 <= 0 || max_iter64 < 0 || isnan(alpha) || isnan(tol))
        return JS_UNDEFINED;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[4], &deg_v) || deg_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[9], &out_v) || out_v.type != JS_TYPED_ARRAY_FLOAT64)
        return JS_UNDEFINED;

    if (yg_views_overlap(&out_v, &starts_v) || yg_views_overlap(&out_v, &neigh_v) ||
        yg_views_overlap(&out_v, &deg_v))
        return JS_UNDEFINED;

    order = (size_t)order64;
    if (deg_v.len < order || out_v.len < order || !yg_validate_csr(&starts_v, &neigh_v, order, &m))
        return JS_UNDEFINED;

    if (has_weights) {
        if (!yg_get_typed_view(ctx, argv[2], &weights_v) || weights_v.type != JS_TYPED_ARRAY_FLOAT64 ||
            weights_v.len < m || yg_views_overlap(&out_v, &weights_v))
            return JS_UNDEFINED;
        weights_ptr = (const double *)weights_v.ptr;
    }
    deg_ptr = (const double *)deg_v.ptr;
    out_ptr = (double *)out_v.ptr;

    norm_w = (double *)malloc((m > 0 ? m : 1) * sizeof(double));
    x = (double *)malloc(order * sizeof(double));
    x_last = (double *)malloc(order * sizeof(double));
    dangling = (uint32_t *)malloc(order * sizeof(uint32_t));
    if (!norm_w || !x || !x_last || !dangling) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    p = 1.0 / (double)order;
    for (i = 0; i < order; i++) {
        uint32_t s0 = yg_tv_get_u32(&starts_v, i);
        uint32_t s1 = yg_tv_get_u32(&starts_v, i + 1);
        double d = deg_ptr[i];
        x[i] = p;
        if (d == 0.0)
            dangling[dang_cnt++] = (uint32_t)i;
        for (j = s0; j < s1; j++) {
            double w = has_weights ? weights_ptr[j] : 1.0;
            norm_w[j] = w / d;
        }
    }

    for (iter = 0; iter < max_iter64; iter++) {
        double *tmp;
        double dangle_sum = 0.0, base_add, err = 0.0;
        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        tmp = x_last;
        x_last = x;
        x = tmp;
        memset(x, 0, order * sizeof(double));

        for (i = 0; i < dang_cnt; i++)
            dangle_sum += x_last[dangling[i]];
        dangle_sum *= alpha;
        base_add = dangle_sum * p + (1.0 - alpha) * p;

        for (i = 0; i < order; i++) {
            uint32_t s0 = yg_tv_get_u32(&starts_v, i);
            uint32_t s1 = yg_tv_get_u32(&starts_v, i + 1);
            double contrib = alpha * x_last[i];
            for (j = s0; j < s1; j++) {
                uint32_t nb = yg_tv_get_u32(&neigh_v, j);
                x[nb] += contrib * norm_w[j];
            }
            x[i] += base_add;
        }

        for (i = 0; i < order; i++)
            err += fabs(x[i] - x_last[i]);
        if (err < (double)order * tol) {
            converged = 1;
            break;
        }
    }

    if (converged)
        memcpy(out_ptr, x, order * sizeof(double));
    ret = converged ? JS_TRUE : JS_FALSE;

done:
    free(dangling);
    free(x_last);
    free(x);
    free(norm_w);
    return ret;
}

/* --- 3E. Brandes Betweenness Centrality (Unweighted BFS & Weighted Dijkstra) --- */
/* graphologyBrandesUnweighted(starts, neighbors, order, directed, normalized, outScores) */
static JSValue js_yg_graphology_brandes_unweighted(JSContext *ctx, JSValueConst this_val,
                                                   int argc, JSValueConst *argv)
{
    int64_t order64 = 0;
    int directed = 1, normalized = 1;
    YgTypedView starts_v, neigh_v, out_v;
    size_t order, m = 0, s, i;
    uint32_t *S = NULL, *Q = NULL;
    int32_t *D = NULL, *pred_head = NULL, *pred_next = NULL;
    uint32_t *pred_val = NULL;
    double *sigma = NULL, *delta = NULL, *out_ptr;
    JSValue ret = JS_FALSE;
    (void)this_val;

    if (argc < 6)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &order64, argv[2]))
        return JS_EXCEPTION;
    directed = JS_ToBool(ctx, argv[3]);
    normalized = JS_ToBool(ctx, argv[4]);
    if (directed < 0 || normalized < 0)
        return JS_EXCEPTION;
    if (order64 < 0)
        return JS_FALSE;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[5], &out_v) || out_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        yg_views_overlap(&out_v, &starts_v) || yg_views_overlap(&out_v, &neigh_v))
        return JS_FALSE;

    order = (size_t)order64;
    if (out_v.len < order || !yg_validate_csr(&starts_v, &neigh_v, order, &m))
        return JS_FALSE;
    out_ptr = (double *)out_v.ptr;
    memset(out_ptr, 0, order * sizeof(double));
    if (order == 0)
        return JS_TRUE;

    S = (uint32_t *)malloc(order * sizeof(uint32_t));
    Q = (uint32_t *)malloc(order * sizeof(uint32_t));
    D = (int32_t *)malloc(order * sizeof(int32_t));
    pred_head = (int32_t *)malloc(order * sizeof(int32_t));
    pred_val = (uint32_t *)malloc((m > 0 ? m : 1) * sizeof(uint32_t));
    pred_next = (int32_t *)malloc((m > 0 ? m : 1) * sizeof(int32_t));
    sigma = (double *)malloc(order * sizeof(double));
    delta = (double *)malloc(order * sizeof(double));
    if (!S || !Q || !D || !pred_head || !pred_val || !pred_next || !sigma || !delta) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (s = 0; s < order; s++) {
        size_t q_head = 0, q_tail = 0, s_len = 0, p_used = 0;
        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        for (i = 0; i < order; i++) {
            pred_head[i] = -1;
            sigma[i] = 0.0;
            D[i] = -1;
        }
        sigma[s] = 1.0;
        D[s] = 0;
        Q[q_tail++] = (uint32_t)s;

        while (q_head < q_tail) {
            uint32_t v = Q[q_head++];
            int32_t dv = D[v];
            double sv = sigma[v];
            uint32_t j, start = yg_tv_get_u32(&starts_v, v), stop = yg_tv_get_u32(&starts_v, v + 1);
            S[s_len++] = v;
            for (j = start; j < stop; j++) {
                uint32_t w = yg_tv_get_u32(&neigh_v, j);
                if (D[w] == -1) {
                    D[w] = dv + 1;
                    Q[q_tail++] = w;
                }
                if (D[w] == dv + 1) {
                    sigma[w] += sv;
                    if (p_used < m) {
                        pred_val[p_used] = v;
                        pred_next[p_used] = pred_head[w];
                        pred_head[w] = (int32_t)p_used;
                        p_used++;
                    }
                }
            }
        }

        for (i = 0; i < s_len; i++)
            delta[S[i]] = 0.0;
        while (s_len > 0) {
            uint32_t w = S[--s_len];
            double coeff = (1.0 + delta[w]) / sigma[w];
            int32_t pe = pred_head[w];
            while (pe != -1) {
                uint32_t v = pred_val[pe];
                delta[v] += sigma[v] * coeff;
                pe = pred_next[pe];
            }
            if ((size_t)w != s)
                out_ptr[w] += delta[w];
        }
    }

    if (normalized) {
        if (order > 2) {
            double scale = 1.0 / ((double)(order - 1) * (double)(order - 2));
            for (i = 0; i < order; i++)
                out_ptr[i] *= scale;
        }
    } else if (!directed) {
        for (i = 0; i < order; i++)
            out_ptr[i] *= 0.5;
    }

    ret = JS_TRUE;

done:
    free(delta);
    free(sigma);
    free(pred_next);
    free(pred_val);
    free(pred_head);
    free(D);
    free(Q);
    free(S);
    return ret;
}

/* Weighted Dijkstra Brandes matching graphology-shortest-path/indexed-brandes.js#createDijkstraIndexedBrandes */
typedef struct {
    double dist;
    uint64_t seq;
    uint32_t pred;
    uint32_t node;
} YgBrandesItem;

static inline int yg_brandes_lt(const YgBrandesItem *a, const YgBrandesItem *b)
{
    if (a->dist != b->dist) return a->dist < b->dist;
    if (a->seq != b->seq) return a->seq < b->seq;
    if (a->pred != b->pred) return a->pred < b->pred;
    return a->node < b->node;
}

static int yg_brandes_heap_push(YgBrandesItem **heap, size_t *len, size_t *cap, YgBrandesItem it)
{
    size_t i;
    if (*len >= *cap) {
        size_t nc = (*cap == 0) ? 64 : (*cap * 2);
        YgBrandesItem *nh = (YgBrandesItem *)realloc(*heap, nc * sizeof(YgBrandesItem));
        if (!nh) return 0;
        *heap = nh;
        *cap = nc;
    }
    i = (*len)++;
    (*heap)[i] = it;
    while (i > 0) {
        size_t p = (i - 1) >> 1;
        if (yg_brandes_lt(&(*heap)[i], &(*heap)[p])) {
            YgBrandesItem tmp = (*heap)[i];
            (*heap)[i] = (*heap)[p];
            (*heap)[p] = tmp;
            i = p;
        } else {
            break;
        }
    }
    return 1;
}

static YgBrandesItem yg_brandes_heap_pop(YgBrandesItem *heap, size_t *len)
{
    YgBrandesItem top = heap[0];
    size_t n = --(*len);
    if (n > 0) {
        size_t i = 0;
        heap[0] = heap[n];
        for (;;) {
            size_t l = 2 * i + 1, r = l + 1, best = i;
            if (l < n && yg_brandes_lt(&heap[l], &heap[best])) best = l;
            if (r < n && yg_brandes_lt(&heap[r], &heap[best])) best = r;
            if (best == i) break;
            {
                YgBrandesItem tmp = heap[i];
                heap[i] = heap[best];
                heap[best] = tmp;
            }
            i = best;
        }
    }
    return top;
}

/* graphologyBrandesWeighted(starts, neighbors, weights, order, directed, normalized, outScores) */
static JSValue js_yg_graphology_brandes_weighted(JSContext *ctx, JSValueConst this_val,
                                                 int argc, JSValueConst *argv)
{
    int64_t order64 = 0;
    int directed = 1, normalized = 1;
    YgTypedView starts_v, neigh_v, weights_v, out_v;
    size_t order, m = 0, s, i;
    const double *weights_ptr;
    double *out_ptr;
    uint32_t *S = NULL, *pred_val = NULL;
    int32_t *pred_head = NULL, *pred_next = NULL;
    size_t pred_cap = 0;
    double *D = NULL, *seen = NULL, *sigma = NULL, *delta = NULL;
    YgBrandesItem *heap = NULL;
    size_t heap_cap = 0;
    JSValue ret = JS_FALSE;
    (void)this_val;

    if (argc < 7)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &order64, argv[3]))
        return JS_EXCEPTION;
    directed = JS_ToBool(ctx, argv[4]);
    normalized = JS_ToBool(ctx, argv[5]);
    if (directed < 0 || normalized < 0)
        return JS_EXCEPTION;
    if (order64 < 0)
        return JS_FALSE;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[2], &weights_v) || weights_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[6], &out_v) || out_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        yg_views_overlap(&out_v, &starts_v) || yg_views_overlap(&out_v, &neigh_v) ||
        yg_views_overlap(&out_v, &weights_v))
        return JS_FALSE;

    order = (size_t)order64;
    if (out_v.len < order || !yg_validate_csr(&starts_v, &neigh_v, order, &m) || weights_v.len < m)
        return JS_FALSE;

    weights_ptr = (const double *)weights_v.ptr;
    for (i = 0; i < m; i++) {
        if (!isfinite(weights_ptr[i]) || weights_ptr[i] <= 0.0)
            return JS_FALSE;
    }

    out_ptr = (double *)out_v.ptr;
    memset(out_ptr, 0, order * sizeof(double));
    if (order == 0)
        return JS_TRUE;

    pred_cap = m + order + 16;
    S = (uint32_t *)malloc(order * sizeof(uint32_t));
    pred_head = (int32_t *)malloc(order * sizeof(int32_t));
    pred_val = (uint32_t *)malloc(pred_cap * sizeof(uint32_t));
    pred_next = (int32_t *)malloc(pred_cap * sizeof(int32_t));
    D = (double *)malloc(order * sizeof(double));
    seen = (double *)malloc(order * sizeof(double));
    sigma = (double *)malloc(order * sizeof(double));
    delta = (double *)malloc(order * sizeof(double));
    if (!S || !pred_head || !pred_val || !pred_next || !D || !seen || !sigma || !delta) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (s = 0; s < order; s++) {
        size_t s_len = 0, heap_len = 0, p_used = 0;
        uint64_t seq = 0;
        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        for (i = 0; i < order; i++) {
            pred_head[i] = -1;
            sigma[i] = 0.0;
            D[i] = -1.0;
            seen[i] = -1.0;
        }
        sigma[s] = 1.0;
        seen[s] = 0.0;
        if (!yg_brandes_heap_push(&heap, &heap_len, &heap_cap, (YgBrandesItem){0.0, seq++, (uint32_t)s, (uint32_t)s})) {
            ret = JS_ThrowOutOfMemory(ctx);
            goto done;
        }

        while (heap_len > 0) {
            YgBrandesItem item = yg_brandes_heap_pop(heap, &heap_len);
            uint32_t v = item.node;
            uint32_t j, start, stop;
            if (D[v] != -1.0)
                continue;
            S[s_len++] = v;
            D[v] = item.dist;
            sigma[v] += sigma[item.pred];

            start = yg_tv_get_u32(&starts_v, v);
            stop = yg_tv_get_u32(&starts_v, v + 1);
            for (j = start; j < stop; j++) {
                uint32_t w = yg_tv_get_u32(&neigh_v, j);
                double cost = item.dist + weights_ptr[j];
                if (D[w] == -1.0 && (seen[w] == -1.0 || cost < seen[w])) {
                    seen[w] = cost;
                    if (!yg_brandes_heap_push(&heap, &heap_len, &heap_cap, (YgBrandesItem){cost, seq++, v, w})) {
                        ret = JS_ThrowOutOfMemory(ctx);
                        goto done;
                    }
                    sigma[w] = 0.0;
                    if (p_used >= pred_cap) {
                        size_t nc = pred_cap * 2;
                        uint32_t *nv = (uint32_t *)realloc(pred_val, nc * sizeof(uint32_t));
                        int32_t *nn = (int32_t *)realloc(pred_next, nc * sizeof(int32_t));
                        if (!nv || !nn) {
                            if (nv) pred_val = nv;
                            if (nn) pred_next = nn;
                            ret = JS_ThrowOutOfMemory(ctx);
                            goto done;
                        }
                        pred_val = nv;
                        pred_next = nn;
                        pred_cap = nc;
                    }
                    pred_val[p_used] = v;
                    pred_next[p_used] = -1;
                    pred_head[w] = (int32_t)p_used;
                    p_used++;
                } else if (cost == seen[w]) {
                    sigma[w] += sigma[v];
                    if (p_used >= pred_cap) {
                        size_t nc = pred_cap * 2;
                        uint32_t *nv = (uint32_t *)realloc(pred_val, nc * sizeof(uint32_t));
                        int32_t *nn = (int32_t *)realloc(pred_next, nc * sizeof(int32_t));
                        if (!nv || !nn) {
                            if (nv) pred_val = nv;
                            if (nn) pred_next = nn;
                            ret = JS_ThrowOutOfMemory(ctx);
                            goto done;
                        }
                        pred_val = nv;
                        pred_next = nn;
                        pred_cap = nc;
                    }
                    pred_val[p_used] = v;
                    pred_next[p_used] = pred_head[w];
                    pred_head[w] = (int32_t)p_used;
                    p_used++;
                }
            }
        }

        for (i = 0; i < s_len; i++)
            delta[S[i]] = 0.0;
        while (s_len > 0) {
            uint32_t w = S[--s_len];
            double coeff = (1.0 + delta[w]) / sigma[w];
            int32_t pe = pred_head[w];
            while (pe != -1) {
                uint32_t v = pred_val[pe];
                delta[v] += sigma[v] * coeff;
                pe = pred_next[pe];
            }
            if ((size_t)w != s)
                out_ptr[w] += delta[w];
        }
    }

    if (normalized) {
        if (order > 2) {
            double scale = 1.0 / ((double)(order - 1) * (double)(order - 2));
            for (i = 0; i < order; i++)
                out_ptr[i] *= scale;
        }
    } else if (!directed) {
        for (i = 0; i < order; i++)
            out_ptr[i] *= 0.5;
    }

    ret = JS_TRUE;

done:
    free(heap);
    free(delta);
    free(sigma);
    free(seen);
    free(D);
    free(pred_next);
    free(pred_val);
    free(pred_head);
    free(S);
    return ret;
}

/* --- 3F. Closeness Centrality (exact parity with graphology-metrics/centrality/closeness.js) --- */
/* graphologyClosenessUnweighted(starts, neighbors, order, wassermanFaust, outScores) */
static JSValue js_yg_graphology_closeness_unweighted(JSContext *ctx, JSValueConst this_val,
                                                     int argc, JSValueConst *argv)
{
    int64_t order64 = 0;
    int wf = 0;
    YgTypedView starts_v, neigh_v, out_v;
    size_t order, m = 0, s;
    uint32_t *Q = NULL, *Q_dist = NULL, *seen = NULL;
    double *out_ptr;
    JSValue ret = JS_FALSE;
    (void)this_val;

    if (argc < 5)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &order64, argv[2]))
        return JS_EXCEPTION;
    wf = JS_ToBool(ctx, argv[3]);
    if (wf < 0)
        return JS_EXCEPTION;
    if (order64 < 0)
        return JS_FALSE;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[4], &out_v) || out_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        yg_views_overlap(&out_v, &starts_v) || yg_views_overlap(&out_v, &neigh_v))
        return JS_FALSE;

    order = (size_t)order64;
    if (out_v.len < order || !yg_validate_csr(&starts_v, &neigh_v, order, &m))
        return JS_FALSE;
    out_ptr = (double *)out_v.ptr;
    if (order == 0)
        return JS_TRUE;

    Q = (uint32_t *)malloc(order * sizeof(uint32_t));
    Q_dist = (uint32_t *)malloc(order * sizeof(uint32_t));
    seen = (uint32_t *)calloc(order, sizeof(uint32_t));
    if (!Q || !Q_dist || !seen) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (s = 0; s < order; s++) {
        uint32_t epoch = (uint32_t)(s + 1);
        size_t q_head = 0, q_tail = 0;
        uint64_t total = 0, count = 0;
        double closeness = 0.0;

        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }

        seen[s] = epoch;
        Q[q_tail] = (uint32_t)s;
        Q_dist[q_tail] = 0;
        q_tail++;

        while (q_head < q_tail) {
            uint32_t n = Q[q_head];
            uint32_t d = Q_dist[q_head];
            uint32_t j, start = yg_tv_get_u32(&starts_v, n), stop = yg_tv_get_u32(&starts_v, n + 1);
            q_head++;
            if (d != 0) {
                total += d;
                count++;
            }
            for (j = start; j < stop; j++) {
                uint32_t nb = yg_tv_get_u32(&neigh_v, j);
                if (seen[nb] == epoch)
                    continue;
                seen[nb] = epoch;
                Q[q_tail] = nb;
                Q_dist[q_tail] = d + 1;
                q_tail++;
            }
        }

        if (total > 0 && order > 1) {
            closeness = (double)count / (double)total;
            if (wf)
                closeness *= (double)count / (double)(order - 1);
        }
        out_ptr[s] = closeness;
    }

    ret = JS_TRUE;

done:
    free(seen);
    free(Q_dist);
    free(Q);
    return ret;
}

/* --- 3G. HITS (exact parity with graphology-metrics/centrality/hits.js) --- */
/* graphologyHITS(starts, neighbors, weights, order, maxIter, tol, normalize, outHubs, outAuth) */
static JSValue js_yg_graphology_hits(JSContext *ctx, JSValueConst this_val,
                                     int argc, JSValueConst *argv)
{
    int64_t order64 = 0, max_iter64 = 100, iter;
    double tol = 1e-8;
    int normalize = 1;
    YgTypedView starts_v, neigh_v, weights_v, hubs_v, auth_v;
    size_t order, m = 0, i, j;
    const double *weights_ptr;
    double *hubs_out, *auth_out;
    double *hubs = NULL, *last_hubs = NULL, *auth = NULL;
    int converged = 0;
    JSValue ret = JS_UNDEFINED;
    (void)this_val;

    if (argc < 9)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &order64, argv[3]) ||
        JS_ToInt64(ctx, &max_iter64, argv[4]) ||
        JS_ToFloat64(ctx, &tol, argv[5]))
        return JS_EXCEPTION;
    normalize = JS_ToBool(ctx, argv[6]);
    if (normalize < 0)
        return JS_EXCEPTION;
    if (order64 <= 0 || max_iter64 < 0 || isnan(tol))
        return JS_UNDEFINED;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[2], &weights_v) || weights_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[7], &hubs_v) || hubs_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[8], &auth_v) || auth_v.type != JS_TYPED_ARRAY_FLOAT64)
        return JS_UNDEFINED;

    if (yg_views_overlap(&hubs_v, &starts_v) || yg_views_overlap(&hubs_v, &neigh_v) ||
        yg_views_overlap(&hubs_v, &weights_v) || yg_views_overlap(&auth_v, &starts_v) ||
        yg_views_overlap(&auth_v, &neigh_v) || yg_views_overlap(&auth_v, &weights_v) ||
        yg_views_overlap(&hubs_v, &auth_v))
        return JS_UNDEFINED;

    order = (size_t)order64;
    if (hubs_v.len < order || auth_v.len < order ||
        !yg_validate_csr(&starts_v, &neigh_v, order, &m) || weights_v.len < m)
        return JS_UNDEFINED;

    weights_ptr = (const double *)weights_v.ptr;
    hubs_out = (double *)hubs_v.ptr;
    auth_out = (double *)auth_v.ptr;

    hubs = (double *)malloc(order * sizeof(double));
    last_hubs = (double *)malloc(order * sizeof(double));
    auth = (double *)malloc(order * sizeof(double));
    if (!hubs || !last_hubs || !auth) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (i = 0; i < order; i++)
        hubs[i] = 1.0 / (double)order;

    for (iter = 0; iter < max_iter64; iter++) {
        double *tmp;
        double max_hub = 0.0, max_auth = 0.0, s_inv, err = 0.0;
        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        tmp = last_hubs;
        last_hubs = hubs;
        hubs = tmp;
        memset(hubs, 0, order * sizeof(double));
        memset(auth, 0, order * sizeof(double));

        for (i = 0; i < order; i++) {
            uint32_t s0 = yg_tv_get_u32(&starts_v, i);
            uint32_t s1 = yg_tv_get_u32(&starts_v, i + 1);
            double lh = last_hubs[i];
            for (j = s0; j < s1; j++) {
                uint32_t nb = yg_tv_get_u32(&neigh_v, j);
                auth[nb] += lh * weights_ptr[j];
                if (auth[nb] > max_auth) max_auth = auth[nb];
            }
        }

        for (i = 0; i < order; i++) {
            uint32_t s0 = yg_tv_get_u32(&starts_v, i);
            uint32_t s1 = yg_tv_get_u32(&starts_v, i + 1);
            for (j = s0; j < s1; j++) {
                uint32_t nb = yg_tv_get_u32(&neigh_v, j);
                hubs[i] += auth[nb] * weights_ptr[j];
                /* Preserves exact upstream graphology-metrics/centrality/hits.js line 139 parity */
                if (hubs[nb] > max_hub) max_hub = hubs[nb];
            }
        }

        s_inv = 1.0 / max_hub;
        for (i = 0; i < order; i++) hubs[i] *= s_inv;
        s_inv = 1.0 / max_auth;
        for (i = 0; i < order; i++) auth[i] *= s_inv;

        for (i = 0; i < order; i++)
            err += fabs(hubs[i] - last_hubs[i]);
        if (err < tol) {
            converged = 1;
            break;
        }
    }

    if (converged) {
        if (normalize) {
            double sa = 0.0, sh = 0.0;
            for (i = 0; i < order; i++) { sa += auth[i]; sh += hubs[i]; }
            sa = 1.0 / sa;
            sh = 1.0 / sh;
            for (i = 0; i < order; i++) {
                auth[i] *= sa;
                hubs[i] *= sh;
            }
        }
        memcpy(hubs_out, hubs, order * sizeof(double));
        memcpy(auth_out, auth, order * sizeof(double));
    }
    ret = converged ? JS_TRUE : JS_FALSE;

done:
    free(auth);
    free(last_hubs);
    free(hubs);
    return ret;
}

/* --- 3H. Eigenvector Centrality (exact parity with graphology-metrics/centrality/eigenvector.js) --- */
/* graphologyEigenvector(starts, neighbors, weights, order, maxIter, tol, outScores) */
static JSValue js_yg_graphology_eigenvector(JSContext *ctx, JSValueConst this_val,
                                            int argc, JSValueConst *argv)
{
    int64_t order64 = 0, max_iter64 = 100, iter;
    double tol = 1e-6;
    YgTypedView starts_v, neigh_v, weights_v, out_v;
    size_t order, m = 0, i, j;
    const double *weights_ptr;
    double *out_ptr, *x = NULL, *x_last = NULL;
    int converged = 0;
    JSValue ret = JS_UNDEFINED;
    (void)this_val;

    if (argc < 7)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &order64, argv[3]) ||
        JS_ToInt64(ctx, &max_iter64, argv[4]) ||
        JS_ToFloat64(ctx, &tol, argv[5]))
        return JS_EXCEPTION;
    if (order64 <= 0 || max_iter64 < 0 || isnan(tol))
        return JS_UNDEFINED;

    if (!yg_get_typed_view(ctx, argv[0], &starts_v) || !yg_is_pointer_typed_view(&starts_v) ||
        !yg_get_typed_view(ctx, argv[1], &neigh_v) || !yg_is_pointer_typed_view(&neigh_v) ||
        !yg_get_typed_view(ctx, argv[2], &weights_v) || weights_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !yg_get_typed_view(ctx, argv[6], &out_v) || out_v.type != JS_TYPED_ARRAY_FLOAT64)
        return JS_UNDEFINED;

    if (yg_views_overlap(&out_v, &starts_v) || yg_views_overlap(&out_v, &neigh_v) ||
        yg_views_overlap(&out_v, &weights_v))
        return JS_UNDEFINED;

    order = (size_t)order64;
    if (out_v.len < order || !yg_validate_csr(&starts_v, &neigh_v, order, &m) || weights_v.len < m)
        return JS_UNDEFINED;

    weights_ptr = (const double *)weights_v.ptr;
    out_ptr = (double *)out_v.ptr;

    x = (double *)malloc(order * sizeof(double));
    x_last = (double *)malloc(order * sizeof(double));
    if (!x || !x_last) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (i = 0; i < order; i++)
        x[i] = 1.0 / (double)order;

    for (iter = 0; iter < max_iter64; iter++) {
        double *tmp;
        double mx = 0.0, s = 0.0, norm, err = 0.0;
        if (qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        tmp = x_last;
        x_last = x;
        x = tmp;
        memcpy(x, x_last, order * sizeof(double));

        for (i = 0; i < order; i++) {
            uint32_t s0 = yg_tv_get_u32(&starts_v, i);
            uint32_t s1 = yg_tv_get_u32(&starts_v, i + 1);
            double xi = x_last[i];
            for (j = s0; j < s1; j++) {
                uint32_t nb = yg_tv_get_u32(&neigh_v, j);
                x[nb] += xi * weights_ptr[j];
            }
        }

        /* safeVariadicHypot matching upstream eigenvector.js */
        for (i = 0; i < order; i++) {
            double av = fabs(x[i]);
            if (av > mx) {
                double ratio = (av != 0.0) ? (mx / av) : 0.0;
                s *= ratio * ratio;
                mx = av;
            }
            if (!(av == 0.0 && mx == 0.0)) {
                double r = av / mx;
                s += r * r;
            }
        }
        norm = isinf(mx) ? 1.0 : (mx * sqrt(s));

        for (i = 0; i < order; i++)
            x[i] /= norm;
        for (i = 0; i < order; i++)
            err += fabs(x[i] - x_last[i]);
        if (err < (double)order * tol) {
            converged = 1;
            break;
        }
    }

    if (converged)
        memcpy(out_ptr, x, order * sizeof(double));
    ret = converged ? JS_TRUE : JS_FALSE;

done:
    free(x_last);
    free(x);
    return ret;
}

/* =========================================================================
   4. Pandemonium C99 Kernels (per-runtime xoshiro256** PRNG)
   ========================================================================= */

static JSValue js_yg_pandemonium_shuffle_in_place(JSContext *ctx, JSValueConst this_val,
                                                  int argc, JSValueConst *argv,
                                                  int magic, JSValue *func_data)
{
    YgTypedView v;
    uint64_t *rng;
    size_t i, n;
    (void)this_val;
    (void)magic;

    if (argc < 1)
        return JS_FALSE;
    rng = yg_get_rng_state(ctx, func_data[0]);
    if (!rng)
        return JS_FALSE;
    if (!yg_get_typed_view(ctx, argv[0], &v))
        return JS_FALSE;
    n = v.len;
    if (n <= 1)
        return JS_TRUE;

    switch (v.bpe) {
    case 1: {
        uint8_t *p = v.ptr;
        for (i = 0; i < n; i++) {
            size_t r = i + (size_t)yg_xoshiro_bounded(rng, (uint64_t)(n - i));
            uint8_t t = p[r]; p[r] = p[i]; p[i] = t;
        }
        break;
    }
    case 2: {
        uint16_t *p = (uint16_t *)v.ptr;
        for (i = 0; i < n; i++) {
            size_t r = i + (size_t)yg_xoshiro_bounded(rng, (uint64_t)(n - i));
            uint16_t t = p[r]; p[r] = p[i]; p[i] = t;
        }
        break;
    }
    case 4: {
        uint32_t *p = (uint32_t *)v.ptr;
        for (i = 0; i < n; i++) {
            size_t r = i + (size_t)yg_xoshiro_bounded(rng, (uint64_t)(n - i));
            uint32_t t = p[r]; p[r] = p[i]; p[i] = t;
        }
        break;
    }
    case 8: {
        uint64_t *p = (uint64_t *)v.ptr;
        for (i = 0; i < n; i++) {
            size_t r = i + (size_t)yg_xoshiro_bounded(rng, (uint64_t)(n - i));
            uint64_t t = p[r]; p[r] = p[i]; p[i] = t;
        }
        break;
    }
    default:
        return JS_FALSE;
    }
    return JS_TRUE;
}

/* Exact upperBound binary search matching pandemonium/weighted-random-index.js */
static JSValue js_yg_pandemonium_weighted_random_index(JSContext *ctx, JSValueConst this_val,
                                                       int argc, JSValueConst *argv)
{
    double val = 0.0;
    YgTypedView v;
    size_t l, i = 0;
    (void)this_val;

    if (argc < 2)
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &val, argv[1]))
        return JS_EXCEPTION;
    if (isnan(val))
        return JS_UNDEFINED;
    if (!yg_get_typed_view(ctx, argv[0], &v))
        return JS_UNDEFINED;

    l = v.len;
    if (v.type == JS_TYPED_ARRAY_FLOAT64) {
        const double *arr = (const double *)v.ptr;
        while (l > 0) {
            size_t d = l >> 1;
            size_t c = i + d;
            if (val < arr[c]) {
                l = d;
            } else {
                i = c + 1;
                l -= d + 1;
            }
        }
    } else {
        while (l > 0) {
            size_t d = l >> 1;
            size_t c = i + d;
            if (val < yg_tv_get_f64(&v, c)) {
                l = d;
            } else {
                i = c + 1;
                l -= d + 1;
            }
        }
    }
    return JS_NewInt64(ctx, (int64_t)i);
}

static JSValue js_yg_pandemonium_random_typed_ints(JSContext *ctx, JSValueConst this_val,
                                                   int argc, JSValueConst *argv,
                                                   int magic, JSValue *func_data)
{
    int64_t min_v = 0, max_v = 0;
    uint64_t span;
    YgTypedView v;
    uint64_t *rng;
    size_t i;
    (void)this_val;
    (void)magic;

    if (argc < 3)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &min_v, argv[1]) || JS_ToInt64(ctx, &max_v, argv[2]))
        return JS_EXCEPTION;
    if (max_v < min_v)
        return JS_FALSE;
    rng = yg_get_rng_state(ctx, func_data[0]);
    if (!rng)
        return JS_FALSE;
    if (!yg_get_typed_view(ctx, argv[0], &v))
        return JS_FALSE;

    span = (uint64_t)max_v - (uint64_t)min_v;
    if (span == UINT64_MAX)
        return JS_FALSE;
    span += 1ULL;

    switch (v.type) {
    case JS_TYPED_ARRAY_INT8: {
        int8_t *p = (int8_t *)v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (int8_t)(uint8_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_UINT8: {
        uint8_t *p = v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (uint8_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_UINT8C: {
        uint8_t *p = v.ptr;
        for (i = 0; i < v.len; i++) {
            int64_t s;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            s = (int64_t)((uint64_t)min_v + yg_xoshiro_bounded(rng, span));
            p[i] = s <= 0 ? 0 : (s >= 255 ? 255 : (uint8_t)s);
        }
        break;
    }
    case JS_TYPED_ARRAY_INT16: {
        int16_t *p = (int16_t *)v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (int16_t)(uint16_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_UINT16: {
        uint16_t *p = (uint16_t *)v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (uint16_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_INT32: {
        int32_t *p = (int32_t *)v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (int32_t)(uint32_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_UINT32: {
        uint32_t *p = (uint32_t *)v.ptr;
        for (i = 0; i < v.len; i++) {
            uint64_t u;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            u = (uint64_t)min_v + yg_xoshiro_bounded(rng, span);
            p[i] = (uint32_t)u;
        }
        break;
    }
    case JS_TYPED_ARRAY_FLOAT32: {
        float *p = (float *)v.ptr;
        for (i = 0; i < v.len; i++) {
            int64_t s;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            s = (int64_t)((uint64_t)min_v + yg_xoshiro_bounded(rng, span));
            p[i] = (float)s;
        }
        break;
    }
    case JS_TYPED_ARRAY_FLOAT64: {
        double *p = (double *)v.ptr;
        for (i = 0; i < v.len; i++) {
            int64_t s;
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            s = (int64_t)((uint64_t)min_v + yg_xoshiro_bounded(rng, span));
            p[i] = (double)s;
        }
        break;
    }
    default:
        return JS_FALSE;
    }
    return JS_TRUE;
}

static JSValue js_yg_pandemonium_random_typed_floats(JSContext *ctx, JSValueConst this_val,
                                                     int argc, JSValueConst *argv,
                                                     int magic, JSValue *func_data)
{
    double min_v = 0.0, max_v = 1.0, diff;
    YgTypedView v;
    uint64_t *rng;
    size_t i;
    (void)this_val;
    (void)magic;

    if (argc < 3)
        return JS_FALSE;
    if (JS_ToFloat64(ctx, &min_v, argv[1]) || JS_ToFloat64(ctx, &max_v, argv[2]))
        return JS_EXCEPTION;
    if (isnan(min_v) || isnan(max_v))
        return JS_FALSE;
    rng = yg_get_rng_state(ctx, func_data[0]);
    if (!rng)
        return JS_FALSE;
    if (!yg_get_typed_view(ctx, argv[0], &v))
        return JS_FALSE;

    diff = max_v - min_v;
    if (v.type == JS_TYPED_ARRAY_FLOAT64) {
        double *p = (double *)v.ptr;
        for (i = 0; i < v.len; i++) {
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            p[i] = min_v + yg_xoshiro_f64(rng) * diff;
        }
    } else if (v.type == JS_TYPED_ARRAY_FLOAT32) {
        float *p = (float *)v.ptr;
        for (i = 0; i < v.len; i++) {
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            p[i] = (float)(min_v + yg_xoshiro_f64(rng) * diff);
        }
    } else {
        for (i = 0; i < v.len; i++) {
            if ((i & 65535u) == 0u && qjs_rt_is_interrupted(ctx))
                return JS_ThrowInternalError(ctx, "interrupted");
            yg_tv_set_f64(&v, i, min_v + yg_xoshiro_f64(rng) * diff);
        }
    }
    return JS_TRUE;
}

/* =========================================================================
   5. Obliterator C99 Fast Paths
   ========================================================================= */

/* obliteratorTakeRange(start, end, step, maxCount) -> JS Array of values */
static JSValue js_yg_obliterator_take_range(JSContext *ctx, JSValueConst this_val,
                                            int argc, JSValueConst *argv)
{
    double start = 0.0, end = 0.0, step = 1.0, max_c_f = INFINITY;
    int64_t start_i, end_i, step_i;
    uint64_t diff, total;
    size_t count = 0, i;
    JSValue arr;
    (void)this_val;

    if (argc < 3)
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &start, argv[0]) ||
        JS_ToFloat64(ctx, &end, argv[1]) ||
        JS_ToFloat64(ctx, &step, argv[2]))
        return JS_EXCEPTION;
    if (argc >= 4 && !JS_IsUndefined(argv[3])) {
        if (JS_ToFloat64(ctx, &max_c_f, argv[3]))
            return JS_EXCEPTION;
    }
    if (!isfinite(start) || !isfinite(end) || !isfinite(step) || step <= 0.0 || isnan(max_c_f))
        return JS_UNDEFINED;
    /* Restrict fast path to exact safe integers so fractional steps preserve
       IEEE-754 cumulative float drift bit-identically with JS fallback. */
    if (floor(start) != start || floor(end) != end || floor(step) != step ||
        fabs(start) > 9007199254740991.0 ||
        fabs(end) > 9007199254740991.0 ||
        step > 9007199254740991.0)
        return JS_UNDEFINED;
    if (max_c_f <= 0.0 || start >= end)
        return JS_NewArray(ctx);

    start_i = (int64_t)start;
    end_i = (int64_t)end;
    step_i = (int64_t)step;
    diff = (uint64_t)end_i - (uint64_t)start_i;
    total = (diff - 1ULL) / (uint64_t)step_i + 1ULL;
    if (isfinite(max_c_f) && max_c_f < (double)total)
        total = (uint64_t)floor(max_c_f);
    if (total > 16777216ULL || (double)step_i * (double)total > 9007199254740991.0)
        return JS_UNDEFINED;
    count = (size_t)total;

    arr = JS_NewArray(ctx);
    if (JS_IsException(arr))
        return arr;

    {
        int64_t cur = start_i;
        for (i = 0; i < count; i++) {
            JSValue v;
            if ((i & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
                JS_FreeValue(ctx, arr);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            v = (cur >= -2147483648LL && cur <= 2147483647LL)
                    ? JS_NewInt32(ctx, (int32_t)cur)
                    : JS_NewFloat64(ctx, (double)cur);
            if (JS_DefinePropertyValueUint32(ctx, arr, (uint32_t)i, v, JS_PROP_C_W_E) < 0) {
                JS_FreeValue(ctx, arr);
                return JS_EXCEPTION;
            }
            cur += step_i;
        }
    }
    return arr;
}

/* obliteratorTakeTyped(typedArr, maxCount) -> JS Array of first min(len, maxCount) items */
static JSValue js_yg_obliterator_take_typed(JSContext *ctx, JSValueConst this_val,
                                            int argc, JSValueConst *argv)
{
    double max_c_f = INFINITY;
    YgTypedView v;
    size_t count, i;
    JSValue arr;
    (void)this_val;

    if (argc < 1)
        return JS_UNDEFINED;
    if (argc >= 2 && !JS_IsUndefined(argv[1])) {
        if (JS_ToFloat64(ctx, &max_c_f, argv[1]))
            return JS_EXCEPTION;
    }
    if (isnan(max_c_f))
        return JS_UNDEFINED;
    if (!yg_get_typed_view(ctx, argv[0], &v))
        return JS_UNDEFINED;
    if (max_c_f <= 0.0 || v.len == 0)
        return JS_NewArray(ctx);
    count = (!isinf(max_c_f) && max_c_f < (double)v.len) ? (size_t)max_c_f : v.len;

    arr = JS_NewArray(ctx);
    if (JS_IsException(arr))
        return arr;
    for (i = 0; i < count; i++) {
        double val;
        JSValue jv;
        if ((i & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
            JS_FreeValue(ctx, arr);
            return JS_ThrowInternalError(ctx, "interrupted");
        }
        val = yg_tv_get_f64(&v, i);
        jv = (v.type == JS_TYPED_ARRAY_INT32 || v.type == JS_TYPED_ARRAY_INT16 ||
              v.type == JS_TYPED_ARRAY_INT8 || v.type == JS_TYPED_ARRAY_UINT16 ||
              v.type == JS_TYPED_ARRAY_UINT8 || v.type == JS_TYPED_ARRAY_UINT8C)
                 ? JS_NewInt32(ctx, (int32_t)val)
                 : JS_NewFloat64(ctx, val);
        if (JS_DefinePropertyValueUint32(ctx, arr, (uint32_t)i, jv, JS_PROP_C_W_E) < 0) {
            JS_FreeValue(ctx, arr);
            return JS_EXCEPTION;
        }
    }
    return arr;
}

/* =========================================================================
   6. Registration on globalThis.__qjs_yomgui_accel (deleted after prelude init)
   ========================================================================= */

void yomgui_accel_install(JSContext *ctx, JSValueConst global)
{
    JSValue obj = JS_NewObjectProto(ctx, JS_NULL);
    uint64_t seed_state[4];
    uint64_t seed;
    JSValue rng_ab;
    int stack_anchor = 0;

    if (JS_IsException(obj)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return;
    }

    /* Seed per-runtime xoshiro256** state from runtime entropy (zero global state). */
    seed = ((uint64_t)(uintptr_t)ctx) ^
           (((uint64_t)(uintptr_t)&stack_anchor) << 13) ^
           ((uint64_t)time(NULL) * 0x9e3779b97f4a7c15ULL) ^
           ((uint64_t)clock() * 0xbf58476d1ce4e5b9ULL);
    seed_state[0] = yg_splitmix64(&seed);
    seed_state[1] = yg_splitmix64(&seed);
    seed_state[2] = yg_splitmix64(&seed);
    seed_state[3] = yg_splitmix64(&seed);
    if ((seed_state[0] | seed_state[1] | seed_state[2] | seed_state[3]) == 0)
        seed_state[0] = 0x243f6a8885a308d3ULL;

    rng_ab = JS_NewArrayBufferCopy(ctx, (const uint8_t *)seed_state, sizeof(seed_state));
    if (JS_IsException(rng_ab)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, obj);
        return;
    }

    /* Talisman kernels */
    JS_SetPropertyStr(ctx, obj, "talismanLevenshtein",
                      JS_NewCFunction(ctx, js_yg_talisman_levenshtein, "talismanLevenshtein", 2));
    JS_SetPropertyStr(ctx, obj, "talismanLevenshteinLimited",
                      JS_NewCFunction(ctx, js_yg_talisman_levenshtein_limited, "talismanLevenshteinLimited", 3));
    JS_SetPropertyStr(ctx, obj, "talismanDamerauLevenshtein",
                      JS_NewCFunction(ctx, js_yg_talisman_damerau_levenshtein, "talismanDamerauLevenshtein", 2));
    JS_SetPropertyStr(ctx, obj, "talismanDamerauLevenshteinLimited",
                      JS_NewCFunction(ctx, js_yg_talisman_damerau_levenshtein_limited, "talismanDamerauLevenshteinLimited", 3));
    JS_SetPropertyStr(ctx, obj, "talismanJaro",
                      JS_NewCFunction(ctx, js_yg_talisman_jaro, "talismanJaro", 2));
    JS_SetPropertyStr(ctx, obj, "talismanJaroWinkler",
                      JS_NewCFunction(ctx, js_yg_talisman_jaro_winkler, "talismanJaroWinkler", 4));
    JS_SetPropertyStr(ctx, obj, "talismanHamming",
                      JS_NewCFunction(ctx, js_yg_talisman_hamming, "talismanHamming", 2));
    JS_SetPropertyStr(ctx, obj, "talismanHammingBitwise",
                      JS_NewCFunction(ctx, js_yg_talisman_hamming_bitwise, "talismanHammingBitwise", 2));
    JS_SetPropertyStr(ctx, obj, "talismanLcs",
                      JS_NewCFunction(ctx, js_yg_talisman_lcs, "talismanLcs", 2));
    JS_SetPropertyStr(ctx, obj, "talismanDice",
                      JS_NewCFunction(ctx, js_yg_talisman_dice, "talismanDice", 2));
    JS_SetPropertyStr(ctx, obj, "talismanSift4",
                      JS_NewCFunction(ctx, js_yg_talisman_sift4, "talismanSift4", 5));
    JS_SetPropertyStr(ctx, obj, "talismanVectorMetric",
                      JS_NewCFunction(ctx, js_yg_talisman_vector_metric, "talismanVectorMetric", 4));
    JS_SetPropertyStr(ctx, obj, "talismanCrc32",
                      JS_NewCFunction(ctx, js_yg_talisman_crc32, "talismanCrc32", 1));
    JS_SetPropertyStr(ctx, obj, "talismanSoundex",
                      JS_NewCFunction(ctx, js_yg_talisman_soundex, "talismanSoundex", 2));

    /* Graphology kernels */
    JS_SetPropertyStr(ctx, obj, "graphologyForceAtlas2Iterate",
                      JS_NewCFunction(ctx, js_yg_graphology_fa2_iterate, "graphologyForceAtlas2Iterate", 6));
    JS_SetPropertyStr(ctx, obj, "graphologyForceIterate",
                      JS_NewCFunction(ctx, js_yg_graphology_force_iterate, "graphologyForceIterate", 6));
    JS_SetPropertyStr(ctx, obj, "graphologyNoverlapIterate",
                      JS_NewCFunctionData2(ctx, js_yg_graphology_noverlap_iterate, "graphologyNoverlapIterate", 8, 0, 1, &rng_ab));
    JS_SetPropertyStr(ctx, obj, "graphologyPageRank",
                      JS_NewCFunction(ctx, js_yg_graphology_pagerank, "graphologyPageRank", 10));
    JS_SetPropertyStr(ctx, obj, "graphologyBrandesUnweighted",
                      JS_NewCFunction(ctx, js_yg_graphology_brandes_unweighted, "graphologyBrandesUnweighted", 6));
    JS_SetPropertyStr(ctx, obj, "graphologyBrandesWeighted",
                      JS_NewCFunction(ctx, js_yg_graphology_brandes_weighted, "graphologyBrandesWeighted", 7));
    JS_SetPropertyStr(ctx, obj, "graphologyClosenessUnweighted",
                      JS_NewCFunction(ctx, js_yg_graphology_closeness_unweighted, "graphologyClosenessUnweighted", 5));
    JS_SetPropertyStr(ctx, obj, "graphologyHITS",
                      JS_NewCFunction(ctx, js_yg_graphology_hits, "graphologyHITS", 9));
    JS_SetPropertyStr(ctx, obj, "graphologyEigenvector",
                      JS_NewCFunction(ctx, js_yg_graphology_eigenvector, "graphologyEigenvector", 7));

    /* Pandemonium kernels (per-runtime xoshiro256**) */
    JS_SetPropertyStr(ctx, obj, "pandemoniumShuffleInPlace",
                      JS_NewCFunctionData2(ctx, js_yg_pandemonium_shuffle_in_place, "pandemoniumShuffleInPlace", 1, 0, 1, &rng_ab));
    JS_SetPropertyStr(ctx, obj, "pandemoniumWeightedRandomIndex",
                      JS_NewCFunction(ctx, js_yg_pandemonium_weighted_random_index, "pandemoniumWeightedRandomIndex", 2));
    JS_SetPropertyStr(ctx, obj, "pandemoniumRandomTypedInts",
                      JS_NewCFunctionData2(ctx, js_yg_pandemonium_random_typed_ints, "pandemoniumRandomTypedInts", 3, 0, 1, &rng_ab));
    JS_SetPropertyStr(ctx, obj, "pandemoniumRandomTypedFloats",
                      JS_NewCFunctionData2(ctx, js_yg_pandemonium_random_typed_floats, "pandemoniumRandomTypedFloats", 3, 0, 1, &rng_ab));

    /* Obliterator kernels */
    JS_SetPropertyStr(ctx, obj, "obliteratorTakeRange",
                      JS_NewCFunction(ctx, js_yg_obliterator_take_range, "obliteratorTakeRange", 4));
    JS_SetPropertyStr(ctx, obj, "obliteratorTakeTyped",
                      JS_NewCFunction(ctx, js_yg_obliterator_take_typed, "obliteratorTakeTyped", 2));

    JS_FreeValue(ctx, rng_ab);
    JS_SetPropertyStr(ctx, global, "__qjs_yomgui_accel", obj);
}
