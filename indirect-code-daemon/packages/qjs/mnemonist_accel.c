/* mnemonist_accel.c provides native C99 hot-path kernels for the embedded
   mnemonist data-structure suite inside QuickJS (run_code / --js / PTC).
   Every kernel operates directly on QuickJS TypedArray buffers or UTF-16
   strings with zero cgo crossings and zero global mutable state. */

#include "mnemonist_accel.h"
#include "shim.h"

#include <math.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

/* =========================================================================
   1. Bit manipulation & TypedArray view helpers
   ========================================================================= */

static inline uint32_t mn_popcnt32(uint32_t x)
{
#if defined(__GNUC__) || defined(__clang__)
    return (uint32_t)__builtin_popcount(x);
#else
    x = x - ((x >> 1) & 0x55555555u);
    x = (x & 0x33333333u) + ((x >> 2) & 0x33333333u);
    return (((x + (x >> 4)) & 0x0f0f0f0fu) * 0x01010101u) >> 24;
#endif
}

static inline uint32_t mn_ctz32(uint32_t x)
{
#if defined(__GNUC__) || defined(__clang__)
    return (uint32_t)__builtin_ctz(x);
#else
    uint32_t n = 0;
    while ((x & 1u) == 0u) {
        x >>= 1;
        n++;
    }
    return n;
#endif
}

typedef struct {
    int type; /* JSTypedArrayEnum */
    uint8_t *ptr;
    size_t len; /* element count */
    size_t bpe;
} MnTypedView;

static int mn_get_typed_view(JSContext *ctx, JSValueConst val, MnTypedView *out)
{
    int ta_type = JS_GetTypedArrayType(val);
    size_t byte_offset = 0, byte_length = 0, bpe = 0, ab_size = 0;
    JSValue ab;
    uint8_t *raw;

    if (ta_type < 0)
        return 0;
    /* Exclude BigInt64 / BigUint64 / Float16 from numeric double/int32 kernels. */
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

static inline int mn_views_overlap(const MnTypedView *a, const MnTypedView *b)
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

static inline uint32_t mn_f64_to_u32_ecma(double val)
{
    double t;
    if (!isfinite(val) || val == 0.0)
        return 0u;
    t = fmod(trunc(val), 4294967296.0);
    if (t < 0.0)
        t += 4294967296.0;
    return (uint32_t)t;
}

static inline double mn_tv_get_f64(const MnTypedView *v, size_t i)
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

static inline uint32_t mn_tv_get_u32(const MnTypedView *v, size_t i)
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
    case JS_TYPED_ARRAY_INT16:
        return (uint32_t)(int32_t)((const int16_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_INT8:
        return (uint32_t)(int32_t)((const int8_t *)v->ptr)[i];
    case JS_TYPED_ARRAY_FLOAT64:
        return (uint32_t)((const double *)v->ptr)[i];
    case JS_TYPED_ARRAY_FLOAT32:
        return (uint32_t)((const float *)v->ptr)[i];
    default:
        return 0;
    }
}

static inline void mn_tv_set_u32(const MnTypedView *v, size_t i, uint32_t val)
{
    switch (v->type) {
    case JS_TYPED_ARRAY_UINT32:
        ((uint32_t *)v->ptr)[i] = val;
        break;
    case JS_TYPED_ARRAY_UINT16:
        ((uint16_t *)v->ptr)[i] = (uint16_t)val;
        break;
    case JS_TYPED_ARRAY_UINT8:
    case JS_TYPED_ARRAY_UINT8C:
        v->ptr[i] = (uint8_t)val;
        break;
    case JS_TYPED_ARRAY_INT32:
        ((int32_t *)v->ptr)[i] = (int32_t)val;
        break;
    case JS_TYPED_ARRAY_FLOAT64:
        ((double *)v->ptr)[i] = (double)val;
        break;
    case JS_TYPED_ARRAY_FLOAT32:
        ((float *)v->ptr)[i] = (float)val;
        break;
    default:
        break;
    }
}

static inline void mn_tv_set_f64(const MnTypedView *v, size_t i, double val)
{
    switch (v->type) {
    case JS_TYPED_ARRAY_FLOAT64:
        ((double *)v->ptr)[i] = val;
        break;
    case JS_TYPED_ARRAY_FLOAT32:
        ((float *)v->ptr)[i] = (float)val;
        break;
    case JS_TYPED_ARRAY_INT32:
        ((int32_t *)v->ptr)[i] = (int32_t)mn_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT32:
        ((uint32_t *)v->ptr)[i] = mn_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_INT16:
        ((int16_t *)v->ptr)[i] = (int16_t)(uint16_t)mn_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT16:
        ((uint16_t *)v->ptr)[i] = (uint16_t)mn_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_INT8:
        ((int8_t *)v->ptr)[i] = (int8_t)(uint8_t)mn_f64_to_u32_ecma(val);
        break;
    case JS_TYPED_ARRAY_UINT8:
        v->ptr[i] = (uint8_t)mn_f64_to_u32_ecma(val);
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

static int mn_is_pointer_typed_view(const MnTypedView *v)
{
    return v->type == JS_TYPED_ARRAY_UINT8 ||
           v->type == JS_TYPED_ARRAY_UINT16 ||
           v->type == JS_TYPED_ARRAY_UINT32 ||
           v->type == JS_TYPED_ARRAY_INT32;
}

/* =========================================================================
   2. Popcount / BitSet / BitVector kernels
   ========================================================================= */

static JSValue js_mn_popcount32(JSContext *ctx, JSValueConst this_val,
                                int argc, JSValueConst *argv)
{
    uint32_t x = 0;
    (void)this_val;
    if (argc < 1)
        return JS_NewUint32(ctx, 0);
    if (JS_ToUint32(ctx, &x, argv[0]))
        return JS_EXCEPTION;
    return JS_NewUint32(ctx, mn_popcnt32(x));
}

/* bitsetRank(u32Array, index) -> uint32 count of 1 bits strictly before index */
static JSValue js_mn_bitset_rank(JSContext *ctx, JSValueConst this_val,
                                 int argc, JSValueConst *argv)
{
    MnTypedView v;
    int64_t idx64 = 0;
    size_t word_idx, j, limit;
    uint32_t pos, total = 0;
    const uint32_t *words;
    (void)this_val;

    if (argc < 2)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &idx64, argv[1]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[0], &v) || v.type != JS_TYPED_ARRAY_UINT32)
        return JS_UNDEFINED;
    if (idx64 <= 0)
        return JS_NewUint32(ctx, 0);

    if ((uint64_t)idx64 >= (uint64_t)v.len * 32u) {
        word_idx = v.len;
        pos = 0;
    } else {
        word_idx = (size_t)((uint64_t)idx64 >> 5);
        pos = (uint32_t)((uint64_t)idx64 & 31u);
    }
    words = (const uint32_t *)v.ptr;
    limit = word_idx < v.len ? word_idx : v.len;

    for (j = 0; j < limit; j++)
        total += mn_popcnt32(words[j]);

    if (word_idx < v.len && pos > 0) {
        uint32_t mask = (1u << pos) - 1u;
        total += mn_popcnt32(words[word_idx] & mask);
    }

    return JS_NewUint32(ctx, total);
}

/* bitsetSelect(u32Array, bitLength, r) -> int32 index of r-th (1-based) set bit or -1 */
static JSValue js_mn_bitset_select(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    MnTypedView v;
    int64_t bit_len64 = 0, r64 = 0;
    size_t word_limit, i;
    uint32_t c = 0, r, tail_bits;
    const uint32_t *words;
    (void)this_val;

    if (argc < 3)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &bit_len64, argv[1]) || JS_ToInt64(ctx, &r64, argv[2]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[0], &v) || v.type != JS_TYPED_ARRAY_UINT32)
        return JS_UNDEFINED;
    if (r64 < 1 || bit_len64 <= 0 || r64 > bit_len64 || r64 > 0xffffffffLL)
        return JS_NewInt32(ctx, -1);

    r = (uint32_t)r64;
    if ((uint64_t)bit_len64 >= (uint64_t)v.len * 32u) {
        word_limit = v.len;
        tail_bits = 0;
    } else {
        word_limit = (size_t)(((uint64_t)bit_len64 + 31u) / 32u);
        tail_bits = (uint32_t)((uint64_t)bit_len64 & 31u);
    }
    words = (const uint32_t *)v.ptr;

    for (i = 0; i < word_limit; i++) {
        uint32_t w = words[i];
        uint32_t pc;
        if (w == 0)
            continue;
        if (i == word_limit - 1 && tail_bits != 0)
            w &= (1u << tail_bits) - 1u;
        if (w == 0)
            continue;
        pc = mn_popcnt32(w);
        if (c + pc < r) {
            c += pc;
            continue;
        }
        /* Target bit is inside word w: peel off (r - c - 1) lowest set bits. */
        {
            uint32_t need = r - c;
            while (need > 1) {
                w &= (w - 1u);
                need--;
            }
            return JS_NewInt64(ctx, (int64_t)i * 32 + (int64_t)mn_ctz32(w));
        }
    }
    return JS_NewInt32(ctx, -1);
}

/* =========================================================================
   3. MurmurHash3 & BloomFilter kernels (bit-exact with mnemonist v0.40.8)
   ========================================================================= */

static inline uint32_t mn_rotl32(uint32_t a, uint32_t b)
{
    return (a << b) | (a >> (32u - b));
}

/* Preserves mnemonist/utils/murmurhash3.js exact sum32 arithmetic for 100% parity. */
static inline uint32_t mn_sum32(uint32_t a, uint32_t b)
{
    return (a & 0xffffu) + (b >> 16) + ((((a >> 16) + b) & 0xffffu) << 16);
}

static inline uint32_t mn_murmur3_finish(uint32_t hash, uint32_t len)
{
    hash ^= len;
    hash ^= hash >> 16;
    hash *= 0x85ebca6bu;
    hash ^= hash >> 13;
    hash *= 0xc2b2ae35u;
    hash ^= hash >> 16;
    return hash;
}

static inline uint32_t mn_murmur3_mix(uint32_t hash, uint32_t k1)
{
    k1 *= 0xcc9e2d51u;
    k1 = mn_rotl32(k1, 15u);
    k1 *= 0x1b873593u;
    hash ^= k1;
    hash = mn_rotl32(hash, 13u);
    hash *= 5u;
    hash = mn_sum32(hash, 0x6b64e654u);
    return hash;
}

static uint32_t mn_murmur3_u16(uint32_t seed, const uint16_t *data, size_t len)
{
    uint32_t hash = seed;
    size_t i = 0;
    for (; i + 4 <= len; i += 4) {
        uint32_t k1 = (uint32_t)data[i] |
                      ((uint32_t)data[i + 1] << 8) |
                      ((uint32_t)data[i + 2] << 16) |
                      ((uint32_t)data[i + 3] << 24);
        hash = mn_murmur3_mix(hash, k1);
    }
    if (len & 3u) {
        uint32_t k1 = 0;
        switch (len & 3u) {
        case 3:
            k1 ^= (uint32_t)data[i + 2] << 16;
            /* fallthrough */
        case 2:
            k1 ^= (uint32_t)data[i + 1] << 8;
            /* fallthrough */
        case 1:
            k1 ^= (uint32_t)data[i];
            k1 *= 0xcc9e2d51u;
            k1 = mn_rotl32(k1, 15u);
            k1 *= 0x1b873593u;
            hash ^= k1;
        }
    }
    return mn_murmur3_finish(hash, (uint32_t)len);
}

static uint32_t mn_murmur3_u8(uint32_t seed, const uint8_t *data, size_t len)
{
    uint32_t hash = seed;
    size_t i = 0;
    for (; i + 4 <= len; i += 4) {
        uint32_t k1 = (uint32_t)data[i] |
                      ((uint32_t)data[i + 1] << 8) |
                      ((uint32_t)data[i + 2] << 16) |
                      ((uint32_t)data[i + 3] << 24);
        hash = mn_murmur3_mix(hash, k1);
    }
    if (len & 3u) {
        uint32_t k1 = 0;
        switch (len & 3u) {
        case 3:
            k1 ^= (uint32_t)data[i + 2] << 16;
            /* fallthrough */
        case 2:
            k1 ^= (uint32_t)data[i + 1] << 8;
            /* fallthrough */
        case 1:
            k1 ^= (uint32_t)data[i];
            k1 *= 0xcc9e2d51u;
            k1 = mn_rotl32(k1, 15u);
            k1 *= 0x1b873593u;
            hash ^= k1;
        }
    }
    return mn_murmur3_finish(hash, (uint32_t)len);
}

static JSValue js_mn_murmurhash3(JSContext *ctx, JSValueConst this_val,
                                 int argc, JSValueConst *argv)
{
    uint32_t seed = 0;
    MnTypedView v;
    (void)this_val;

    if (argc < 2)
        return JS_UNDEFINED;
    if (JS_ToUint32(ctx, &seed, argv[0]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[1], &v))
        return JS_UNDEFINED;

    if (v.type == JS_TYPED_ARRAY_UINT16)
        return JS_NewUint32(ctx, mn_murmur3_u16(seed, (const uint16_t *)v.ptr, v.len));
    if (v.type == JS_TYPED_ARRAY_UINT8 || v.type == JS_TYPED_ARRAY_UINT8C)
        return JS_NewUint32(ctx, mn_murmur3_u8(seed, v.ptr, v.len));

    /* Generic integer TypedArray path */
    if (v.type == JS_TYPED_ARRAY_UINT32 || v.type == JS_TYPED_ARRAY_INT32 ||
        v.type == JS_TYPED_ARRAY_INT16 || v.type == JS_TYPED_ARRAY_INT8) {
        uint32_t hash = seed;
        size_t i = 0;
        for (; i + 4 <= v.len; i += 4) {
            uint32_t k1 = mn_tv_get_u32(&v, i) |
                          (mn_tv_get_u32(&v, i + 1) << 8) |
                          (mn_tv_get_u32(&v, i + 2) << 16) |
                          (mn_tv_get_u32(&v, i + 3) << 24);
            hash = mn_murmur3_mix(hash, k1);
        }
        if (v.len & 3u) {
            uint32_t k1 = 0;
            switch (v.len & 3u) {
            case 3:
                k1 ^= mn_tv_get_u32(&v, i + 2) << 16;
                /* fallthrough */
            case 2:
                k1 ^= mn_tv_get_u32(&v, i + 1) << 8;
                /* fallthrough */
            case 1:
                k1 ^= mn_tv_get_u32(&v, i);
                k1 *= 0xcc9e2d51u;
                k1 = mn_rotl32(k1, 15u);
                k1 *= 0x1b873593u;
                hash ^= k1;
            }
        }
        return JS_NewUint32(ctx, mn_murmur3_finish(hash, (uint32_t)v.len));
    }

    return JS_UNDEFINED;
}

static JSValue js_mn_bloom_op(JSContext *ctx, int is_add, int argc, JSValueConst *argv)
{
    MnTypedView v;
    size_t str_len = 0;
    uint8_t *data;
    int32_t hash_fns = 0;
    const uint16_t *u16;
    uint64_t bit_len;
    int32_t i;

    if (argc < 3)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &hash_fns, argv[1]))
        return JS_EXCEPTION;
    if (!JS_IsString(argv[2]))
        return JS_UNDEFINED;
    if (!mn_get_typed_view(ctx, argv[0], &v) || v.type != JS_TYPED_ARRAY_UINT8 || v.len == 0)
        return JS_UNDEFINED;
    u16 = JS_ToCStringLenUTF16(ctx, &str_len, argv[2]);
    if (!u16)
        return JS_EXCEPTION;

    data = v.ptr;
    bit_len = (uint64_t)v.len * 8u;
    for (i = 0; i < hash_fns; i++) {
        uint32_t seed, h;
        uint64_t idx;
        uint8_t mask;
        if ((i & 255) == 0 && qjs_rt_is_interrupted(ctx)) {
            JS_FreeCStringUTF16(ctx, u16);
            return JS_ThrowInternalError(ctx, "interrupted");
        }
        seed = ((uint32_t)i * 0xFBA4C795u);
        h = mn_murmur3_u16(seed, u16, str_len);
        idx = (uint64_t)h % bit_len;
        mask = (uint8_t)(1u << (idx & 7u));
        if (is_add) {
            data[idx >> 3] |= mask;
        } else {
            if (!(data[idx >> 3] & mask)) {
                JS_FreeCStringUTF16(ctx, u16);
                return JS_FALSE;
            }
        }
    }
    JS_FreeCStringUTF16(ctx, u16);
    return JS_TRUE;
}

static JSValue js_mn_bloom_add(JSContext *ctx, JSValueConst this_val,
                               int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_bloom_op(ctx, 1, argc, argv);
}

static JSValue js_mn_bloom_test(JSContext *ctx, JSValueConst this_val,
                                int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_bloom_op(ctx, 0, argc, argv);
}

/* =========================================================================
   4. Introsort (inplaceQuickSort & inplaceQuickSortIndices) + Binary Search
   ========================================================================= */

static inline int mn_f64_lt(double a, double b)
{
    return a < b;
}

static inline int mn_f64_gt(double a, double b)
{
    return a > b;
}

static void mn_insertion_sort_tv(const MnTypedView *v, size_t lo, size_t hi)
{
    size_t i, j;
    for (i = lo + 1; i < hi; i++) {
        double key = mn_tv_get_f64(v, i);
        j = i;
        while (j > lo && mn_f64_gt(mn_tv_get_f64(v, j - 1), key)) {
            mn_tv_set_f64(v, j, mn_tv_get_f64(v, j - 1));
            j--;
        }
        mn_tv_set_f64(v, j, key);
    }
}

static void mn_heapsort_tv(const MnTypedView *v, size_t lo, size_t hi)
{
    size_t n = hi - lo;
    size_t start = n / 2;
    size_t end = n;
    while (end > 1) {
        size_t root;
        if (start > 0) {
            start--;
        } else {
            double tmp;
            end--;
            tmp = mn_tv_get_f64(v, lo + end);
            mn_tv_set_f64(v, lo + end, mn_tv_get_f64(v, lo));
            mn_tv_set_f64(v, lo, tmp);
        }
        root = start;
        while (root * 2 + 1 < end) {
            size_t child = root * 2 + 1;
            double rval = mn_tv_get_f64(v, lo + root);
            double cval = mn_tv_get_f64(v, lo + child);
            if (child + 1 < end) {
                double c2 = mn_tv_get_f64(v, lo + child + 1);
                if (mn_f64_lt(cval, c2)) {
                    child++;
                    cval = c2;
                }
            }
            if (mn_f64_lt(rval, cval)) {
                mn_tv_set_f64(v, lo + root, cval);
                mn_tv_set_f64(v, lo + child, rval);
                root = child;
            } else {
                break;
            }
        }
    }
}

static void mn_introsort_tv(const MnTypedView *v, size_t lo, size_t hi, int depth_limit)
{
    while (hi - lo > 16) {
        size_t mid, i, j;
        double a, b, c, pivot;
        if (depth_limit <= 0) {
            mn_heapsort_tv(v, lo, hi);
            return;
        }
        depth_limit--;

        /* Median-of-three pivot */
        mid = lo + ((hi - lo) >> 1);
        a = mn_tv_get_f64(v, lo);
        b = mn_tv_get_f64(v, mid);
        c = mn_tv_get_f64(v, hi - 1);
        if (a < b) {
            if (b < c) pivot = b;
            else if (a < c) pivot = c;
            else pivot = a;
        } else {
            if (a < c) pivot = a;
            else if (b < c) pivot = c;
            else pivot = b;
        }

        i = lo;
        j = hi;
        for (;;) {
            while (i < hi && mn_tv_get_f64(v, i) < pivot) i++;
            do { j--; } while (j > lo && mn_tv_get_f64(v, j) > pivot);
            if (i >= hi || i >= j) break;
            {
                double tmp = mn_tv_get_f64(v, i);
                mn_tv_set_f64(v, i, mn_tv_get_f64(v, j));
                mn_tv_set_f64(v, j, tmp);
            }
            i++;
        }
        if (j + 1 >= hi) {
            mn_heapsort_tv(v, lo, hi);
            return;
        }
        /* Recurse on smaller partition, loop on larger to keep O(log n) stack */
        if (j + 1 - lo < hi - (j + 1)) {
            mn_introsort_tv(v, lo, j + 1, depth_limit);
            lo = j + 1;
        } else {
            mn_introsort_tv(v, j + 1, hi, depth_limit);
            hi = j + 1;
        }
    }
    if (hi - lo > 1)
        mn_insertion_sort_tv(v, lo, hi);
}

static int mn_log2_depth(size_t n)
{
    int d = 0;
    while (n > 1) {
        n >>= 1;
        d++;
    }
    return d * 2;
}

static void mn_insertion_sort_idx(const MnTypedView *vals, const MnTypedView *idxs,
                                  size_t lo, size_t hi)
{
    size_t i, j;
    for (i = lo + 1; i < hi; i++) {
        uint32_t ki = mn_tv_get_u32(idxs, i);
        double kv = mn_tv_get_f64(vals, ki);
        j = i;
        while (j > lo) {
            uint32_t pi = mn_tv_get_u32(idxs, j - 1);
            if (!(mn_tv_get_f64(vals, pi) > kv))
                break;
            mn_tv_set_u32(idxs, j, pi);
            j--;
        }
        mn_tv_set_u32(idxs, j, ki);
    }
}

static void mn_heapsort_idx(const MnTypedView *vals, const MnTypedView *idxs,
                            size_t lo, size_t hi)
{
    size_t n = hi - lo;
    size_t start = n / 2;
    size_t end = n;
    while (end > 1) {
        size_t root;
        if (start > 0) {
            start--;
        } else {
            uint32_t tmp;
            end--;
            tmp = mn_tv_get_u32(idxs, lo + end);
            mn_tv_set_u32(idxs, lo + end, mn_tv_get_u32(idxs, lo));
            mn_tv_set_u32(idxs, lo, tmp);
        }
        root = start;
        while (root * 2 + 1 < end) {
            size_t child = root * 2 + 1;
            uint32_t ri = mn_tv_get_u32(idxs, lo + root);
            uint32_t ci = mn_tv_get_u32(idxs, lo + child);
            double rv = mn_tv_get_f64(vals, ri);
            double cv = mn_tv_get_f64(vals, ci);
            if (child + 1 < end) {
                uint32_t c2i = mn_tv_get_u32(idxs, lo + child + 1);
                double c2v = mn_tv_get_f64(vals, c2i);
                if (cv < c2v) {
                    child++;
                    ci = c2i;
                    cv = c2v;
                }
            }
            if (rv < cv) {
                mn_tv_set_u32(idxs, lo + root, ci);
                mn_tv_set_u32(idxs, lo + child, ri);
                root = child;
            } else {
                break;
            }
        }
    }
}

static void mn_introsort_idx(const MnTypedView *vals, const MnTypedView *idxs,
                             size_t lo, size_t hi, int depth_limit)
{
    while (hi - lo > 16) {
        size_t mid, i, j;
        double a, b, c, pivot;
        if (depth_limit <= 0) {
            mn_heapsort_idx(vals, idxs, lo, hi);
            return;
        }
        depth_limit--;

        mid = lo + ((hi - lo) >> 1);
        a = mn_tv_get_f64(vals, mn_tv_get_u32(idxs, lo));
        b = mn_tv_get_f64(vals, mn_tv_get_u32(idxs, mid));
        c = mn_tv_get_f64(vals, mn_tv_get_u32(idxs, hi - 1));
        if (a < b) {
            if (b < c) pivot = b;
            else if (a < c) pivot = c;
            else pivot = a;
        } else {
            if (a < c) pivot = a;
            else if (b < c) pivot = c;
            else pivot = b;
        }

        i = lo;
        j = hi;
        for (;;) {
            while (i < hi && mn_tv_get_f64(vals, mn_tv_get_u32(idxs, i)) < pivot) i++;
            do { j--; } while (j > lo && mn_tv_get_f64(vals, mn_tv_get_u32(idxs, j)) > pivot);
            if (i >= hi || i >= j) break;
            {
                uint32_t tmp = mn_tv_get_u32(idxs, i);
                mn_tv_set_u32(idxs, i, mn_tv_get_u32(idxs, j));
                mn_tv_set_u32(idxs, j, tmp);
            }
            i++;
        }
        if (j + 1 >= hi) {
            mn_heapsort_idx(vals, idxs, lo, hi);
            return;
        }
        if (j + 1 - lo < hi - (j + 1)) {
            mn_introsort_idx(vals, idxs, lo, j + 1, depth_limit);
            lo = j + 1;
        } else {
            mn_introsort_idx(vals, idxs, j + 1, hi, depth_limit);
            hi = j + 1;
        }
    }
    if (hi - lo > 1)
        mn_insertion_sort_idx(vals, idxs, lo, hi);
}

/* Validate indices are in bounds of vals and no NaNs in Float32/Float64 */
static int mn_tv_has_nan(const MnTypedView *v, size_t lo, size_t hi)
{
    size_t i;
    if (v->type == JS_TYPED_ARRAY_FLOAT64) {
        const double *p = (const double *)v->ptr;
        for (i = lo; i < hi; i++)
            if (isnan(p[i])) return 1;
    } else if (v->type == JS_TYPED_ARRAY_FLOAT32) {
        const float *p = (const float *)v->ptr;
        for (i = lo; i < hi; i++)
            if (isnan(p[i])) return 1;
    }
    return 0;
}

static JSValue js_mn_inplace_quicksort(JSContext *ctx, JSValueConst this_val,
                                       int argc, JSValueConst *argv)
{
    MnTypedView v;
    int64_t lo = 0, hi = 0;
    (void)this_val;

    if (argc < 3)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &lo, argv[1]) || JS_ToInt64(ctx, &hi, argv[2]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[0], &v))
        return JS_FALSE;
    if (lo < 0) lo = 0;
    if (hi < 0) hi = 0;
    if (lo > (int64_t)v.len) lo = (int64_t)v.len;
    if (hi > (int64_t)v.len) hi = (int64_t)v.len;
    if (hi <= lo || hi - lo <= 1)
        return JS_TRUE;
    if (mn_tv_has_nan(&v, (size_t)lo, (size_t)hi))
        return JS_FALSE;

    mn_introsort_tv(&v, (size_t)lo, (size_t)hi, mn_log2_depth((size_t)(hi - lo)));
    return JS_TRUE;
}

static JSValue js_mn_inplace_quicksort_indices(JSContext *ctx, JSValueConst this_val,
                                               int argc, JSValueConst *argv)
{
    MnTypedView vals, idxs;
    int64_t lo = 0, hi = 0;
    size_t i;
    (void)this_val;

    if (argc < 4)
        return JS_FALSE;
    if (JS_ToInt64(ctx, &lo, argv[2]) || JS_ToInt64(ctx, &hi, argv[3]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[0], &vals) ||
        !mn_get_typed_view(ctx, argv[1], &idxs) || !mn_is_pointer_typed_view(&idxs) ||
        mn_views_overlap(&vals, &idxs))
        return JS_FALSE;
    if (lo < 0) lo = 0;
    if (hi < 0) hi = 0;
    if (lo > (int64_t)idxs.len) lo = (int64_t)idxs.len;
    if (hi > (int64_t)idxs.len) hi = (int64_t)idxs.len;
    if (hi <= lo || hi - lo <= 1)
        return JS_TRUE;

    /* Bounds & NaN check */
    for (i = (size_t)lo; i < (size_t)hi; i++) {
        uint32_t idx = mn_tv_get_u32(&idxs, i);
        if (idx >= vals.len)
            return JS_FALSE;
        if ((vals.type == JS_TYPED_ARRAY_FLOAT64 || vals.type == JS_TYPED_ARRAY_FLOAT32) &&
            isnan(mn_tv_get_f64(&vals, idx)))
            return JS_FALSE;
    }

    mn_introsort_idx(&vals, &idxs, (size_t)lo, (size_t)hi, mn_log2_depth((size_t)(hi - lo)));
    return JS_TRUE;
}

static JSValue js_mn_binary_search_op(JSContext *ctx, int mode, int argc, JSValueConst *argv)
{
    /* mode: 0=search, 1=lowerBound, 2=upperBound */
    MnTypedView v;
    double needle = 0;
    int64_t lo = 0, hi = 0;
    int has_hi = 0;

    if (argc < 2 || !JS_IsNumber(argv[1]))
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &needle, argv[1]))
        return JS_EXCEPTION;
    if (isnan(needle))
        return JS_UNDEFINED;

    if (argc >= 3 && !JS_IsUndefined(argv[2])) {
        if (JS_ToInt64(ctx, &lo, argv[2])) return JS_EXCEPTION;
    }
    if (argc >= 4 && !JS_IsUndefined(argv[3])) {
        if (JS_ToInt64(ctx, &hi, argv[3])) return JS_EXCEPTION;
        has_hi = 1;
    }
    if (!mn_get_typed_view(ctx, argv[0], &v))
        return JS_UNDEFINED;
    if (!has_hi)
        hi = (int64_t)v.len;
    if (lo < 0) lo = 0;
    if (hi < 0) hi = 0;
    if (lo > (int64_t)v.len) lo = (int64_t)v.len;
    if (hi > (int64_t)v.len) hi = (int64_t)v.len;

    if (mode == 0) {
        int64_t r;
        if (hi <= lo)
            return JS_NewInt32(ctx, -1);
        r = hi - 1;
        while (lo <= r) {
            int64_t mid = lo + ((r - lo) >> 1);
            double cur = mn_tv_get_f64(&v, (size_t)mid);
            if (cur > needle) r = mid - 1;
            else if (cur < needle) lo = mid + 1;
            else return JS_NewInt64(ctx, mid);
        }
        return JS_NewInt32(ctx, -1);
    } else if (mode == 1) {
        while (lo < hi) {
            int64_t mid = lo + ((hi - lo) >> 1);
            if (needle <= mn_tv_get_f64(&v, (size_t)mid)) hi = mid;
            else lo = mid + 1;
        }
        return JS_NewInt64(ctx, lo);
    } else {
        while (lo < hi) {
            int64_t mid = lo + ((hi - lo) >> 1);
            if (needle >= mn_tv_get_f64(&v, (size_t)mid)) lo = mid + 1;
            else hi = mid;
        }
        return JS_NewInt64(ctx, lo);
    }
}

static JSValue js_mn_binary_search(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_binary_search_op(ctx, 0, argc, argv);
}

static JSValue js_mn_lower_bound(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_binary_search_op(ctx, 1, argc, argv);
}

static JSValue js_mn_upper_bound(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_binary_search_op(ctx, 2, argc, argv);
}

static JSValue js_mn_lower_bound_indices(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    MnTypedView vals, idxs;
    double needle = 0;
    int64_t lo = 0, hi = 0;
    int has_hi = 0;
    (void)this_val;

    if (argc < 3 || !JS_IsNumber(argv[2]))
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &needle, argv[2]))
        return JS_EXCEPTION;
    if (isnan(needle))
        return JS_UNDEFINED;

    if (argc >= 4 && !JS_IsUndefined(argv[3])) {
        if (JS_ToInt64(ctx, &lo, argv[3])) return JS_EXCEPTION;
    }
    if (argc >= 5 && !JS_IsUndefined(argv[4])) {
        if (JS_ToInt64(ctx, &hi, argv[4])) return JS_EXCEPTION;
        has_hi = 1;
    }
    if (!mn_get_typed_view(ctx, argv[0], &vals) ||
        !mn_get_typed_view(ctx, argv[1], &idxs) || !mn_is_pointer_typed_view(&idxs))
        return JS_UNDEFINED;
    if (!has_hi)
        hi = (int64_t)idxs.len;
    if (lo < 0) lo = 0;
    if (hi < 0) hi = 0;
    if (lo > (int64_t)idxs.len) lo = (int64_t)idxs.len;
    if (hi > (int64_t)idxs.len) hi = (int64_t)idxs.len;

    while (lo < hi) {
        int64_t mid = lo + ((hi - lo) >> 1);
        uint32_t idx = mn_tv_get_u32(&idxs, (size_t)mid);
        if (idx >= vals.len)
            return JS_UNDEFINED;
        if (needle <= mn_tv_get_f64(&vals, idx)) hi = mid;
        else lo = mid + 1;
    }
    return JS_NewInt64(ctx, lo);
}

/* =========================================================================
   5. Linear-time Suffix Array (DC3 / Karkkainen-Sanders) + GSA LCP
   ========================================================================= */

static inline int mn_leq2(int32_t a1, int32_t a2, int32_t b1, int32_t b2)
{
    return (a1 < b1 || (a1 == b1 && a2 <= b2));
}

static inline int mn_leq3(int32_t a1, int32_t a2, int32_t a3,
                          int32_t b1, int32_t b2, int32_t b3)
{
    return (a1 < b1 || (a1 == b1 && mn_leq2(a2, a3, b2, b3)));
}

static int mn_radix_pass(const int32_t *a, int32_t *b, const int32_t *r,
                         int32_t n, int32_t K)
{
    int32_t *c = (int32_t *)calloc((size_t)(K + 1), sizeof(int32_t));
    int32_t i, sum;
    if (!c)
        return 0;
    for (i = 0; i < n; i++)
        c[r[a[i]]]++;
    for (i = 0, sum = 0; i <= K; i++) {
        int32_t t = c[i];
        c[i] = sum;
        sum += t;
    }
    for (i = 0; i < n; i++)
        b[c[r[a[i]]]++] = a[i];
    free(c);
    return 1;
}

/* DC3 linear-time suffix array builder.
   s has length n + 3 with s[n] = s[n+1] = s[n+2] = 0 and all s[0..n-1] in [1..K].
   Returns 1 on success, 0 on OOM. */
static int mn_dc3(const int32_t *s, int32_t *SA, int32_t n, int32_t K)
{
    int32_t n0 = (n + 2) / 3;
    int32_t n1 = (n + 1) / 3;
    int32_t n2 = n / 3;
    int32_t n02 = n0 + n2;
    int32_t *s12 = NULL, *SA12 = NULL, *s0 = NULL, *SA0 = NULL;
    int32_t i, j, name, c0, c1, c2, p, t, k;
    int ok = 0;

    if (n <= 0)
        return 1;
    if (n == 1) {
        SA[0] = 0;
        return 1;
    }

    s12 = (int32_t *)calloc((size_t)(n02 + 3), sizeof(int32_t));
    SA12 = (int32_t *)calloc((size_t)(n02 + 3), sizeof(int32_t));
    s0 = (int32_t *)malloc((size_t)n0 * sizeof(int32_t));
    SA0 = (int32_t *)malloc((size_t)n0 * sizeof(int32_t));
    if (!s12 || !SA12 || !s0 || !SA0)
        goto cleanup;

    for (i = 0, j = 0; i < n + (n0 - n1); i++) {
        if (i % 3 != 0)
            s12[j++] = i;
    }

    if (!mn_radix_pass(s12, SA12, s + 2, n02, K)) goto cleanup;
    if (!mn_radix_pass(SA12, s12, s + 1, n02, K)) goto cleanup;
    if (!mn_radix_pass(s12, SA12, s, n02, K)) goto cleanup;

    name = 0;
    c0 = -1;
    c1 = -1;
    c2 = -1;
    for (i = 0; i < n02; i++) {
        if (s[SA12[i]] != c0 || s[SA12[i] + 1] != c1 || s[SA12[i] + 2] != c2) {
            name++;
            c0 = s[SA12[i]];
            c1 = s[SA12[i] + 1];
            c2 = s[SA12[i] + 2];
        }
        if (SA12[i] % 3 == 1)
            s12[SA12[i] / 3] = name;
        else
            s12[SA12[i] / 3 + n0] = name;
    }

    if (name < n02) {
        if (!mn_dc3(s12, SA12, n02, name))
            goto cleanup;
        for (i = 0; i < n02; i++)
            s12[SA12[i]] = i + 1;
    } else {
        for (i = 0; i < n02; i++)
            SA12[s12[i] - 1] = i;
    }

    for (i = 0, j = 0; i < n02; i++) {
        if (SA12[i] < n0)
            s0[j++] = 3 * SA12[i];
    }
    if (!mn_radix_pass(s0, SA0, s, n0, K))
        goto cleanup;

    for (p = 0, t = n0 - n1, k = 0; k < n; k++) {
        int32_t idx12 = (SA12[t] < n0 ? SA12[t] * 3 + 1 : (SA12[t] - n0) * 3 + 2);
        int32_t idx0 = SA0[p];
        int cmp;
        if (SA12[t] < n0)
            cmp = mn_leq2(s[idx12], s12[SA12[t] + n0], s[idx0], s12[idx0 / 3]);
        else
            cmp = mn_leq3(s[idx12], s[idx12 + 1], s12[SA12[t] - n0 + 1],
                          s[idx0], s[idx0 + 1], s12[idx0 / 3 + n0]);
        if (cmp) {
            SA[k] = idx12;
            t++;
            if (t == n02) {
                for (k++; p < n0; p++, k++)
                    SA[k] = SA0[p];
            }
        } else {
            SA[k] = idx0;
            p++;
            if (p == n0) {
                for (k++; t < n02; t++, k++)
                    SA[k] = (SA12[t] < n0 ? SA12[t] * 3 + 1 : (SA12[t] - n0) * 3 + 2);
            }
        }
    }
    ok = 1;

cleanup:
    free(s12);
    free(SA12);
    free(s0);
    free(SA0);
    return ok;
}

static JSValue mn_build_sa_js_array(JSContext *ctx, const int32_t *s_in, int32_t n, int32_t K)
{
    int32_t *sa;
    JSValue arr;
    int32_t i;

    if (n <= 0)
        return JS_NewArray(ctx);
    sa = (int32_t *)malloc((size_t)n * sizeof(int32_t));
    if (!sa)
        return JS_ThrowOutOfMemory(ctx);
    if (!mn_dc3(s_in, sa, n, K)) {
        free(sa);
        return JS_ThrowOutOfMemory(ctx);
    }
    arr = JS_NewArray(ctx);
    if (JS_IsException(arr)) {
        free(sa);
        return arr;
    }
    for (i = 0; i < n; i++) {
        if (JS_DefinePropertyValueUint32(ctx, arr, (uint32_t)i, JS_NewInt32(ctx, sa[i]), JS_PROP_C_W_E) < 0) {
            free(sa);
            JS_FreeValue(ctx, arr);
            return JS_EXCEPTION;
        }
    }
    free(sa);
    return arr;
}

/* suffixArrayFromString(str) -> JS Array of suffix start indices */
static JSValue js_mn_sa_from_string(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    const uint16_t *u16;
    size_t len = 0, i;
    int32_t *s;
    int32_t max_c = 0;
    JSValue res;
    (void)this_val;

    if (argc < 1 || !JS_IsString(argv[0]))
        return JS_UNDEFINED;
    u16 = JS_ToCStringLenUTF16(ctx, &len, argv[0]);
    if (!u16)
        return JS_EXCEPTION;
    if (len == 0) {
        JS_FreeCStringUTF16(ctx, u16);
        return JS_NewArray(ctx);
    }
    if (len > 0x0fffffffu) {
        JS_FreeCStringUTF16(ctx, u16);
        return JS_ThrowRangeError(ctx, "suffix array input too large");
    }

    s = (int32_t *)calloc(len + 3, sizeof(int32_t));
    if (!s) {
        JS_FreeCStringUTF16(ctx, u16);
        return JS_ThrowOutOfMemory(ctx);
    }
    /* Shift code units by +1 so charCode 0 is distinct from DC3 sentinel 0. */
    for (i = 0; i < len; i++) {
        int32_t v = (int32_t)u16[i] + 1;
        s[i] = v;
        if (v > max_c) max_c = v;
    }
    JS_FreeCStringUTF16(ctx, u16);

    res = mn_build_sa_js_array(ctx, s, (int32_t)len, max_c);
    free(s);
    return res;
}

/* suffixArrayFromInt32(int32Arr, len, maxAlphabet) -> JS Array of suffix indices */
static JSValue js_mn_sa_from_int32(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    MnTypedView v;
    int32_t n = 0, max_k = 0, i;
    int32_t *s;
    const int32_t *src;
    JSValue res;
    (void)this_val;

    if (argc < 3)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &n, argv[1]) || JS_ToInt32(ctx, &max_k, argv[2]))
        return JS_EXCEPTION;
    if (!mn_get_typed_view(ctx, argv[0], &v) || v.type != JS_TYPED_ARRAY_INT32)
        return JS_UNDEFINED;
    if (n <= 0)
        return JS_NewArray(ctx);
    if (n > 0x0fffffff || (size_t)n > v.len || max_k < 0 || max_k > 0x1fffffff)
        return JS_UNDEFINED;

    s = (int32_t *)calloc((size_t)n + 3, sizeof(int32_t));
    if (!s)
        return JS_ThrowOutOfMemory(ctx);
    src = (const int32_t *)v.ptr;
    for (i = 0; i < n; i++) {
        if (src[i] < 0 || src[i] > max_k) {
            free(s);
            return JS_UNDEFINED;
        }
        s[i] = src[i] + 1;
    }
    res = mn_build_sa_js_array(ctx, s, n, max_k + 1);
    free(s);
    return res;
}

/* gsaLcsString(textStr, saArray, firstLength) -> [start, length] */
static JSValue js_mn_gsa_lcs_string(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    const uint16_t *u16;
    size_t text_len = 0;
    int32_t first_len = 0;
    int64_t sa_len = 0, i;
    int32_t best_start = 0, best_len = 0;
    int32_t prev_s = 0;
    JSValue out;
    (void)this_val;

    if (argc < 3 || !JS_IsString(argv[0]) || !JS_IsArray(argv[1]))
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &first_len, argv[2]))
        return JS_EXCEPTION;
    if (JS_GetLength(ctx, argv[1], &sa_len))
        return JS_EXCEPTION;
    u16 = JS_ToCStringLenUTF16(ctx, &text_len, argv[0]);
    if (!u16)
        return JS_EXCEPTION;

    if (sa_len > 1 && (size_t)sa_len == text_len) {
        JSValue v0 = JS_GetPropertyUint32(ctx, argv[1], 0);
        if (JS_IsException(v0) || JS_ToInt32(ctx, &prev_s, v0)) {
            JS_FreeValue(ctx, v0);
            JS_FreeCStringUTF16(ctx, u16);
            return JS_EXCEPTION;
        }
        JS_FreeValue(ctx, v0);

        for (i = 1; i < sa_len; i++) {
            int32_t cur_s = 0;
            JSValue vi = JS_GetPropertyUint32(ctx, argv[1], (uint32_t)i);
            if (JS_IsException(vi) || JS_ToInt32(ctx, &cur_s, vi)) {
                JS_FreeValue(ctx, vi);
                JS_FreeCStringUTF16(ctx, u16);
                return JS_EXCEPTION;
            }
            JS_FreeValue(ctx, vi);

            if (!((cur_s < first_len && prev_s < first_len) ||
                  (cur_s > first_len && prev_s > first_len))) {
                if (cur_s >= 0 && prev_s >= 0 &&
                    (size_t)cur_s < text_len && (size_t)prev_s < text_len) {
                    size_t rem_s = text_len - (size_t)cur_s;
                    size_t rem_t = text_len - (size_t)prev_s;
                    size_t max_lcp = rem_s < rem_t ? rem_s : rem_t;
                    size_t lcp = 0;
                    if (max_lcp > (size_t)best_len) {
                        while (lcp < max_lcp && u16[(size_t)cur_s + lcp] == u16[(size_t)prev_s + lcp])
                            lcp++;
                        if (lcp > (size_t)best_len) {
                            best_len = (int32_t)lcp;
                            best_start = cur_s;
                        }
                    }
                }
            }
            prev_s = cur_s;
        }
    }

    JS_FreeCStringUTF16(ctx, u16);
    out = JS_NewArray(ctx);
    if (JS_IsException(out))
        return out;
    if (JS_DefinePropertyValueUint32(ctx, out, 0, JS_NewInt32(ctx, best_start), JS_PROP_C_W_E) < 0 ||
        JS_DefinePropertyValueUint32(ctx, out, 1, JS_NewInt32(ctx, best_len), JS_PROP_C_W_E) < 0) {
        JS_FreeValue(ctx, out);
        return JS_EXCEPTION;
    }
    return out;
}

/* =========================================================================
   6. KDTree Build, Nearest Neighbor & k-NN kernels
   ========================================================================= */

typedef struct {
    int32_t dim;
    size_t lo;
    size_t hi;
    int32_t parent;
    int32_t dir;
} MnKDBuildTask;

static int mn_fetch_kd_axis_vals(JSContext *ctx, JSValueConst axes_val, int32_t dims,
                                 JSValue *vals_out, int32_t *fetched_out)
{
    int32_t d;
    *fetched_out = 0;
    for (d = 0; d < dims; d++) {
        JSValue elem = JS_GetPropertyUint32(ctx, axes_val, (uint32_t)d);
        if (JS_IsException(elem)) {
            JS_FreeValue(ctx, JS_GetException(ctx));
            return 0;
        }
        vals_out[d] = elem;
        *fetched_out = d + 1;
    }
    return 1;
}

static int mn_bind_kd_axis_views(JSContext *ctx, const JSValue *vals, int32_t dims,
                                 const double **axes_out, size_t *n_out)
{
    int32_t d;
    size_t n = 0;
    for (d = 0; d < dims; d++) {
        MnTypedView av;
        if (!mn_get_typed_view(ctx, vals[d], &av) || av.type != JS_TYPED_ARRAY_FLOAT64)
            return 0;
        if (d == 0)
            n = av.len;
        else if (av.len != n)
            return 0;
        axes_out[d] = (const double *)av.ptr;
    }
    *n_out = n;
    return 1;
}

static void mn_free_js_vals(JSContext *ctx, JSValue *vals, int32_t count)
{
    int32_t i;
    for (i = 0; i < count; i++)
        JS_FreeValue(ctx, vals[i]);
}

static int mn_extract_query(JSContext *ctx, JSValueConst q_val, int32_t dims, double *q_out)
{
    MnTypedView qv;
    int32_t d;
    if (mn_get_typed_view(ctx, q_val, &qv) && (int32_t)qv.len >= dims) {
        for (d = 0; d < dims; d++) {
            double val = mn_tv_get_f64(&qv, (size_t)d);
            if (isnan(val))
                return 0;
            q_out[d] = val;
        }
        return 1;
    }
    for (d = 0; d < dims; d++) {
        JSValue elem = JS_GetPropertyUint32(ctx, q_val, (uint32_t)d);
        double val = 0.0;
        if (JS_IsException(elem)) {
            if (JS_HasException(ctx))
                JS_FreeValue(ctx, JS_GetException(ctx));
            return 0;
        }
        if (!JS_IsNumber(elem) || JS_ToFloat64(ctx, &val, elem)) {
            JS_FreeValue(ctx, elem);
            if (JS_HasException(ctx))
                JS_FreeValue(ctx, JS_GetException(ctx));
            return 0;
        }
        JS_FreeValue(ctx, elem);
        if (isnan(val))
            return 0;
        q_out[d] = val;
    }
    return 1;
}

static inline double mn_kd_sqdist(int32_t dims, const double *const *axes,
                                  uint32_t pivot, const double *query)
{
    double dist = 0.0;
    int32_t d;
    for (d = 0; d < dims; d++) {
        double step = axes[d][pivot] - query[d];
        dist += step * step;
    }
    return dist;
}

/* kdtreeBuild(dims, axes, ids, pivots, lefts, rights) -> bool */
static JSValue js_mn_kd_build(JSContext *ctx, JSValueConst this_val,
                              int argc, JSValueConst *argv)
{
    int32_t dims = 0, axis_fetched = 0;
    MnTypedView ids_v, piv_v, left_v, right_v;
    const double *axes_stack[32];
    const double **axes = axes_stack;
    JSValue axis_vals_stack[32];
    JSValue *axis_vals = axis_vals_stack;
    MnKDBuildTask *stack = NULL;
    size_t stack_cap = 64, stack_len = 0, n = 0, node_idx = 0;
    JSValue ret = JS_FALSE;
    (void)this_val;

    if (argc < 6)
        return JS_FALSE;
    if (JS_ToInt32(ctx, &dims, argv[0]))
        return JS_EXCEPTION;
    if (dims <= 0)
        return JS_FALSE;

    if (dims > 32) {
        axes = (const double **)malloc((size_t)dims * sizeof(double *));
        axis_vals = (JSValue *)malloc((size_t)dims * sizeof(JSValue));
        if (!axes || !axis_vals) {
            ret = JS_ThrowOutOfMemory(ctx);
            goto done;
        }
    }
    /* Perform all JS property lookups BEFORE extracting any raw TypedArray pointers. */
    if (!mn_fetch_kd_axis_vals(ctx, argv[1], dims, axis_vals, &axis_fetched))
        goto done;
    if (!mn_bind_kd_axis_views(ctx, axis_vals, dims, axes, &n) || n == 0)
        goto done;
    if (!mn_get_typed_view(ctx, argv[2], &ids_v) || !mn_is_pointer_typed_view(&ids_v) ||
        !mn_get_typed_view(ctx, argv[3], &piv_v) || !mn_is_pointer_typed_view(&piv_v) ||
        !mn_get_typed_view(ctx, argv[4], &left_v) || !mn_is_pointer_typed_view(&left_v) ||
        !mn_get_typed_view(ctx, argv[5], &right_v) || !mn_is_pointer_typed_view(&right_v) ||
        ids_v.len != n || piv_v.len != n || left_v.len != n || right_v.len != n) {
        goto done;
    }
    if (mn_views_overlap(&ids_v, &piv_v) || mn_views_overlap(&ids_v, &left_v) ||
        mn_views_overlap(&ids_v, &right_v) || mn_views_overlap(&piv_v, &left_v) ||
        mn_views_overlap(&piv_v, &right_v) || mn_views_overlap(&left_v, &right_v)) {
        goto done;
    }
    /* Reject aliased axis buffers, NaNs, or out-of-range ids so JS fallback handles bizarre inputs safely. */
    {
        int32_t d;
        size_t i;
        for (i = 0; i < n; i++) {
            if (mn_tv_get_u32(&ids_v, i) >= n)
                goto done;
        }
        for (d = 0; d < dims; d++) {
            MnTypedView ax_v = {JS_TYPED_ARRAY_FLOAT64, (uint8_t *)axes[d], n, sizeof(double)};
            if (mn_views_overlap(&ax_v, &ids_v) || mn_views_overlap(&ax_v, &piv_v) ||
                mn_views_overlap(&ax_v, &left_v) || mn_views_overlap(&ax_v, &right_v))
                goto done;
            for (i = 0; i < n; i++) {
                if (isnan(axes[d][i]))
                    goto done;
            }
        }
    }

    stack = (MnKDBuildTask *)malloc(stack_cap * sizeof(MnKDBuildTask));
    if (!stack) {
        ret = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    stack[stack_len++] = (MnKDBuildTask){0, 0, n, -1, 0};

    while (stack_len > 0) {
        MnKDBuildTask step;
        MnTypedView axis_v;
        size_t span, median;
        uint32_t pivot;
        int32_t next_d;

        if ((node_idx & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
            ret = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        step = stack[--stack_len];

        axis_v.type = JS_TYPED_ARRAY_FLOAT64;
        axis_v.ptr = (uint8_t *)axes[step.dim];
        axis_v.len = n;
        axis_v.bpe = sizeof(double);

        if (step.hi - step.lo > 1)
            mn_introsort_idx(&axis_v, &ids_v, step.lo, step.hi, mn_log2_depth(step.hi - step.lo));

        span = step.hi - step.lo;
        median = step.lo + (span >> 1);
        pivot = mn_tv_get_u32(&ids_v, median);
        mn_tv_set_u32(&piv_v, node_idx, pivot);

        if (step.parent > -1) {
            if (step.dir == 0)
                mn_tv_set_u32(&left_v, (size_t)step.parent, (uint32_t)(node_idx + 1));
            else
                mn_tv_set_u32(&right_v, (size_t)step.parent, (uint32_t)(node_idx + 1));
        }

        next_d = (step.dim + 1) % dims;
        if (stack_len + 2 > stack_cap) {
            size_t new_cap = stack_cap * 2;
            MnKDBuildTask *ns = (MnKDBuildTask *)realloc(stack, new_cap * sizeof(MnKDBuildTask));
            if (!ns) {
                ret = JS_ThrowOutOfMemory(ctx);
                goto done;
            }
            stack = ns;
            stack_cap = new_cap;
        }

        if (median != step.lo && median != step.hi - 1)
            stack[stack_len++] = (MnKDBuildTask){next_d, median + 1, step.hi, (int32_t)node_idx, 1};
        if (median != step.lo)
            stack[stack_len++] = (MnKDBuildTask){next_d, step.lo, median, (int32_t)node_idx, 0};

        node_idx++;
    }
    ret = JS_TRUE;

done:
    free(stack);
    mn_free_js_vals(ctx, axis_vals, axis_fetched);
    if (axis_vals != axis_vals_stack)
        free(axis_vals);
    if (axes != axes_stack)
        free(axes);
    return ret;
}

typedef struct {
    int32_t dim;
    uint32_t node;
    uint8_t phase; /* 0 = enter, 1 = check far child */
    double dx2;
    uint32_t far_node;
    int32_t next_dim;
} MnKDSearchFrame;

/* kdtreeNearest(dims, axes, pivots, lefts, rights, query) -> [bestPivot, visited] */
static JSValue js_mn_kd_nearest(JSContext *ctx, JSValueConst this_val,
                                int argc, JSValueConst *argv)
{
    int32_t dims = 0, axis_fetched = 0;
    MnTypedView piv_v, left_v, right_v;
    const double *axes_stack[32];
    const double **axes = axes_stack;
    JSValue axis_vals_stack[32];
    JSValue *axis_vals = axis_vals_stack;
    double q_stack[32];
    double *query = q_stack;
    MnKDSearchFrame *stack = NULL;
    size_t stack_cap = 128, stack_len = 0, n = 0;
    double best_dist = INFINITY;
    int64_t best_pivot = -1;
    uint32_t visited = 0;
    JSValue res = JS_UNDEFINED;
    (void)this_val;

    if (argc < 6)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &dims, argv[0]))
        return JS_EXCEPTION;
    if (dims <= 0)
        return JS_UNDEFINED;

    if (dims > 32) {
        axes = (const double **)malloc((size_t)dims * sizeof(double *));
        axis_vals = (JSValue *)malloc((size_t)dims * sizeof(JSValue));
        query = (double *)malloc((size_t)dims * sizeof(double));
        if (!axes || !axis_vals || !query) {
            res = JS_ThrowOutOfMemory(ctx);
            goto done;
        }
    }
    /* Perform all JS property lookups / coercions BEFORE extracting raw TypedArray pointers. */
    if (!mn_extract_query(ctx, argv[5], dims, query))
        goto done;
    if (!mn_fetch_kd_axis_vals(ctx, argv[1], dims, axis_vals, &axis_fetched))
        goto done;
    if (!mn_bind_kd_axis_views(ctx, axis_vals, dims, axes, &n) || n == 0)
        goto done;
    if (!mn_get_typed_view(ctx, argv[2], &piv_v) || !mn_is_pointer_typed_view(&piv_v) ||
        !mn_get_typed_view(ctx, argv[3], &left_v) || !mn_is_pointer_typed_view(&left_v) ||
        !mn_get_typed_view(ctx, argv[4], &right_v) || !mn_is_pointer_typed_view(&right_v) ||
        piv_v.len != n || left_v.len != n || right_v.len != n)
        goto done;

    stack = (MnKDSearchFrame *)malloc(stack_cap * sizeof(MnKDSearchFrame));
    if (!stack) {
        res = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    stack[stack_len++] = (MnKDSearchFrame){0, 0, 0, 0.0, 0, 0};

    {
        size_t steps = 0;
        while (stack_len > 0) {
            MnKDSearchFrame *f = &stack[stack_len - 1];
            if ((++steps & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
                res = JS_ThrowInternalError(ctx, "interrupted");
                goto done;
            }
            if (f->phase == 1) {
                double dx2 = f->dx2;
                uint32_t far_node = f->far_node;
                int32_t next_dim = f->next_dim;
                stack_len--;
                if (far_node != 0 && dx2 < best_dist) {
                    if (stack_len >= n) {
                        res = JS_UNDEFINED;
                        goto done;
                    }
                    stack[stack_len++] = (MnKDSearchFrame){next_dim, far_node - 1, 0, 0.0, 0, 0};
                }
                continue;
            }
            {
                uint32_t node = f->node;
                int32_t d = f->dim;
                uint32_t left, right, pivot;
                double dist, dx;
                uint32_t near_node, far_node;
                int32_t next_dim;

                if (visited >= n) {
                    res = JS_UNDEFINED;
                    goto done;
                }
                if (node >= n) {
                    stack_len--;
                    continue;
                }
                left = mn_tv_get_u32(&left_v, node);
                right = mn_tv_get_u32(&right_v, node);
                pivot = mn_tv_get_u32(&piv_v, node);
                if (pivot >= n) {
                    stack_len--;
                    continue;
                }
                dist = mn_kd_sqdist(dims, axes, pivot, query);

                visited++;
                if (dist < best_dist) {
                    best_pivot = (int64_t)pivot;
                    best_dist = dist;
                    if (dist == 0.0) {
                        stack_len--;
                        continue;
                    }
                }

                dx = axes[d][pivot] - query[d];
                next_dim = (d + 1) % dims;
                if (dx > 0.0) {
                    near_node = left;
                    far_node = right;
                } else {
                    near_node = right;
                    far_node = left;
                }

                f->phase = 1;
                f->dx2 = dx * dx;
                f->far_node = far_node;
                f->next_dim = next_dim;

                if (near_node != 0) {
                    if (stack_len >= n) {
                        res = JS_UNDEFINED;
                        goto done;
                    }
                    if (stack_len >= stack_cap) {
                        size_t nc = stack_cap * 2;
                        MnKDSearchFrame *ns = (MnKDSearchFrame *)realloc(stack, nc * sizeof(MnKDSearchFrame));
                        if (!ns) {
                            res = JS_ThrowOutOfMemory(ctx);
                            goto done;
                        }
                        stack = ns;
                        stack_cap = nc;
                    }
                    stack[stack_len++] = (MnKDSearchFrame){next_dim, near_node - 1, 0, 0.0, 0, 0};
                }
            }
        }
    }

    res = JS_NewArray(ctx);
    if (!JS_IsException(res)) {
        if (JS_DefinePropertyValueUint32(ctx, res, 0,
                                         best_pivot >= 0 ? JS_NewInt64(ctx, best_pivot) : JS_NULL,
                                         JS_PROP_C_W_E) < 0 ||
            JS_DefinePropertyValueUint32(ctx, res, 1, JS_NewUint32(ctx, visited), JS_PROP_C_W_E) < 0) {
            JS_FreeValue(ctx, res);
            res = JS_EXCEPTION;
        }
    }

done:
    free(stack);
    mn_free_js_vals(ctx, axis_vals, axis_fetched);
    if (axis_vals != axis_vals_stack) free(axis_vals);
    if (axes != axes_stack) free(axes);
    if (query != q_stack) free(query);
    return res;
}

typedef struct {
    double dist;
    uint32_t seq;
    uint32_t pivot;
} MnKNNItem;

/* Exact match with mnemonist createTupleComparator(3) (ascending order) */
static inline int mn_knn_gt(const MnKNNItem *a, const MnKNNItem *b)
{
    if (a->dist != b->dist)
        return a->dist > b->dist;
    if (a->seq != b->seq)
        return a->seq > b->seq;
    return a->pivot > b->pivot;
}

/* FixedReverseHeap max-heap push matching mnemonist/fixed-reverse-heap */
static void mn_knn_heap_push(MnKNNItem *heap, size_t *size, size_t cap, MnKNNItem item)
{
    size_t sz = *size;
    if (sz == cap) {
        /* If item >= heap[0] (worst kept), discard */
        if (!mn_knn_gt(&heap[0], &item))
            return;
        /* Replace root and sift down (max-heap) */
        heap[0] = item;
        {
            size_t i = 0;
            for (;;) {
                size_t left = 2 * i + 1;
                size_t right = left + 1;
                size_t largest = i;
                if (left < sz && mn_knn_gt(&heap[left], &heap[largest]))
                    largest = left;
                if (right < sz && mn_knn_gt(&heap[right], &heap[largest]))
                    largest = right;
                if (largest == i)
                    break;
                {
                    MnKNNItem tmp = heap[i];
                    heap[i] = heap[largest];
                    heap[largest] = tmp;
                }
                i = largest;
            }
        }
        return;
    }

    /* Insert at end and sift up */
    heap[sz] = item;
    (*size) = sz + 1;
    {
        size_t i = sz;
        while (i > 0) {
            size_t parent = (i - 1) >> 1;
            if (mn_knn_gt(&heap[i], &heap[parent])) {
                MnKNNItem tmp = heap[i];
                heap[i] = heap[parent];
                heap[parent] = tmp;
                i = parent;
            } else {
                break;
            }
        }
    }
}

/* Consume max-heap into ascending order (matches FixedReverseHeap.consume) */
static void mn_knn_heap_sort_asc(MnKNNItem *heap, size_t sz)
{
    while (sz > 1) {
        MnKNNItem tmp = heap[0];
        sz--;
        heap[0] = heap[sz];
        heap[sz] = tmp;
        {
            size_t i = 0;
            for (;;) {
                size_t left = 2 * i + 1;
                size_t right = left + 1;
                size_t largest = i;
                if (left < sz && mn_knn_gt(&heap[left], &heap[largest]))
                    largest = left;
                if (right < sz && mn_knn_gt(&heap[right], &heap[largest]))
                    largest = right;
                if (largest == i)
                    break;
                {
                    MnKNNItem sw = heap[i];
                    heap[i] = heap[largest];
                    heap[largest] = sw;
                }
                i = largest;
            }
        }
    }
}

/* kdtreeKNN(dims, axes, pivots, lefts, rights, k, query) -> [pivotsArr, visited] */
static JSValue js_mn_kd_knn(JSContext *ctx, JSValueConst this_val,
                            int argc, JSValueConst *argv)
{
    int32_t dims = 0, k32 = 0, axis_fetched = 0;
    size_t k, n = 0, heap_sz = 0, stack_cap = 128, stack_len = 0, i;
    MnTypedView piv_v, left_v, right_v;
    const double *axes_stack[32];
    const double **axes = axes_stack;
    JSValue axis_vals_stack[32];
    JSValue *axis_vals = axis_vals_stack;
    double q_stack[32];
    double *query = q_stack;
    MnKDSearchFrame *stack = NULL;
    MnKNNItem *heap = NULL;
    uint32_t visited = 0;
    JSValue res = JS_UNDEFINED, out_arr;
    (void)this_val;

    if (argc < 7)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &dims, argv[0]) || JS_ToInt32(ctx, &k32, argv[5]))
        return JS_EXCEPTION;
    if (dims <= 0 || k32 <= 0)
        return JS_UNDEFINED;

    if (dims > 32) {
        axes = (const double **)malloc((size_t)dims * sizeof(double *));
        axis_vals = (JSValue *)malloc((size_t)dims * sizeof(JSValue));
        query = (double *)malloc((size_t)dims * sizeof(double));
        if (!axes || !axis_vals || !query) {
            res = JS_ThrowOutOfMemory(ctx);
            goto done;
        }
    }
    if (!mn_extract_query(ctx, argv[6], dims, query))
        goto done;
    if (!mn_fetch_kd_axis_vals(ctx, argv[1], dims, axis_vals, &axis_fetched))
        goto done;
    if (!mn_bind_kd_axis_views(ctx, axis_vals, dims, axes, &n) || n == 0)
        goto done;
    if (!mn_get_typed_view(ctx, argv[2], &piv_v) || !mn_is_pointer_typed_view(&piv_v) ||
        !mn_get_typed_view(ctx, argv[3], &left_v) || !mn_is_pointer_typed_view(&left_v) ||
        !mn_get_typed_view(ctx, argv[4], &right_v) || !mn_is_pointer_typed_view(&right_v) ||
        piv_v.len != n || left_v.len != n || right_v.len != n)
        goto done;

    k = (size_t)k32;
    if (k > n) k = n;

    stack = (MnKDSearchFrame *)malloc(stack_cap * sizeof(MnKDSearchFrame));
    heap = (MnKNNItem *)malloc(k * sizeof(MnKNNItem));
    if (!stack || !heap) {
        res = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    stack[stack_len++] = (MnKDSearchFrame){0, 0, 0, 0.0, 0, 0};

    {
        size_t steps = 0;
        while (stack_len > 0) {
            MnKDSearchFrame *f = &stack[stack_len - 1];
            if ((++steps & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
                res = JS_ThrowInternalError(ctx, "interrupted");
                goto done;
            }
            if (f->phase == 1) {
                double dx2 = f->dx2;
                uint32_t far_node = f->far_node;
                int32_t next_dim = f->next_dim;
                stack_len--;
                if (far_node != 0 && (heap_sz < k || dx2 < heap[0].dist)) {
                    if (stack_len >= n) {
                        res = JS_UNDEFINED;
                        goto done;
                    }
                    stack[stack_len++] = (MnKDSearchFrame){next_dim, far_node - 1, 0, 0.0, 0, 0};
                }
                continue;
            }
            {
                uint32_t node = f->node;
                int32_t d = f->dim;
                uint32_t left, right, pivot;
                double dist, point, split, dx;
                uint32_t near_node, far_node;
                int32_t next_dim = (d + 1) % dims;

                if (visited >= n) {
                    res = JS_UNDEFINED;
                    goto done;
                }
                if (node >= n) {
                    stack_len--;
                    continue;
                }
                left = mn_tv_get_u32(&left_v, node);
                right = mn_tv_get_u32(&right_v, node);
                pivot = mn_tv_get_u32(&piv_v, node);
                if (pivot >= n) {
                    stack_len--;
                    continue;
                }
                dist = mn_kd_sqdist(dims, axes, pivot, query);
                point = query[d];
                split = axes[d][pivot];
                dx = point - split;

                mn_knn_heap_push(heap, &heap_sz, k, (MnKNNItem){dist, visited++, pivot});

                if (point < split) {
                    near_node = left;
                    far_node = right;
                } else {
                    near_node = right;
                    far_node = left;
                }

                f->phase = 1;
                f->dx2 = dx * dx;
                f->far_node = far_node;
                f->next_dim = next_dim;

                if (near_node != 0) {
                    if (stack_len >= n) {
                        res = JS_UNDEFINED;
                        goto done;
                    }
                    if (stack_len >= stack_cap) {
                        size_t nc = stack_cap * 2;
                        MnKDSearchFrame *ns = (MnKDSearchFrame *)realloc(stack, nc * sizeof(MnKDSearchFrame));
                        if (!ns) {
                            res = JS_ThrowOutOfMemory(ctx);
                            goto done;
                        }
                        stack = ns;
                        stack_cap = nc;
                    }
                    stack[stack_len++] = (MnKDSearchFrame){next_dim, near_node - 1, 0, 0.0, 0, 0};
                }
            }
        }
    }

    mn_knn_heap_sort_asc(heap, heap_sz);

    out_arr = JS_NewArray(ctx);
    if (JS_IsException(out_arr)) {
        res = out_arr;
        goto done;
    }
    for (i = 0; i < heap_sz; i++) {
        if (JS_DefinePropertyValueUint32(ctx, out_arr, (uint32_t)i, JS_NewUint32(ctx, heap[i].pivot), JS_PROP_C_W_E) < 0) {
            JS_FreeValue(ctx, out_arr);
            res = JS_EXCEPTION;
            goto done;
        }
    }

    res = JS_NewArray(ctx);
    if (JS_IsException(res)) {
        JS_FreeValue(ctx, out_arr);
        goto done;
    }
    if (JS_DefinePropertyValueUint32(ctx, res, 0, out_arr, JS_PROP_C_W_E) < 0) {
        JS_FreeValue(ctx, res);
        res = JS_EXCEPTION;
        goto done;
    }
    if (JS_DefinePropertyValueUint32(ctx, res, 1, JS_NewUint32(ctx, visited), JS_PROP_C_W_E) < 0) {
        JS_FreeValue(ctx, res);
        res = JS_EXCEPTION;
        goto done;
    }

done:
    free(heap);
    free(stack);
    mn_free_js_vals(ctx, axis_vals, axis_fetched);
    if (axis_vals != axis_vals_stack) free(axis_vals);
    if (axes != axes_stack) free(axes);
    if (query != q_stack) free(query);
    return res;
}

/* kdtreeLinearKNN(dims, axes, pivots, k, query) -> pivotsArr */
static JSValue js_mn_kd_linear_knn(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    int32_t dims = 0, k32 = 0, axis_fetched = 0;
    size_t k, n = 0, heap_sz = 0, i;
    MnTypedView piv_v;
    const double *axes_stack[32];
    const double **axes = axes_stack;
    JSValue axis_vals_stack[32];
    JSValue *axis_vals = axis_vals_stack;
    double q_stack[32];
    double *query = q_stack;
    MnKNNItem *heap = NULL;
    JSValue res = JS_UNDEFINED;
    (void)this_val;

    if (argc < 5)
        return JS_UNDEFINED;
    if (JS_ToInt32(ctx, &dims, argv[0]) || JS_ToInt32(ctx, &k32, argv[3]))
        return JS_EXCEPTION;
    if (dims <= 0 || k32 <= 0)
        return JS_UNDEFINED;

    if (dims > 32) {
        axes = (const double **)malloc((size_t)dims * sizeof(double *));
        axis_vals = (JSValue *)malloc((size_t)dims * sizeof(JSValue));
        query = (double *)malloc((size_t)dims * sizeof(double));
        if (!axes || !axis_vals || !query) {
            res = JS_ThrowOutOfMemory(ctx);
            goto done;
        }
    }
    if (!mn_extract_query(ctx, argv[4], dims, query))
        goto done;
    if (!mn_fetch_kd_axis_vals(ctx, argv[1], dims, axis_vals, &axis_fetched))
        goto done;
    if (!mn_bind_kd_axis_views(ctx, axis_vals, dims, axes, &n) || n == 0)
        goto done;
    if (!mn_get_typed_view(ctx, argv[2], &piv_v) || !mn_is_pointer_typed_view(&piv_v) || piv_v.len != n)
        goto done;

    k = (size_t)k32;
    if (k > n) k = n;
    heap = (MnKNNItem *)malloc(k * sizeof(MnKNNItem));
    if (!heap) {
        res = JS_ThrowOutOfMemory(ctx);
        goto done;
    }

    for (i = 0; i < n; i++) {
        uint32_t piv;
        double dist;
        if ((i & 4095u) == 0u && qjs_rt_is_interrupted(ctx)) {
            res = JS_ThrowInternalError(ctx, "interrupted");
            goto done;
        }
        piv = mn_tv_get_u32(&piv_v, i);
        if (piv >= n)
            continue;
        dist = mn_kd_sqdist(dims, axes, piv, query);
        mn_knn_heap_push(heap, &heap_sz, k, (MnKNNItem){dist, (uint32_t)i, piv});
    }
    mn_knn_heap_sort_asc(heap, heap_sz);

    res = JS_NewArray(ctx);
    if (!JS_IsException(res)) {
        for (i = 0; i < heap_sz; i++) {
            if (JS_DefinePropertyValueUint32(ctx, res, (uint32_t)i, JS_NewUint32(ctx, heap[i].pivot), JS_PROP_C_W_E) < 0) {
                JS_FreeValue(ctx, res);
                res = JS_EXCEPTION;
                break;
            }
        }
    }

done:
    free(heap);
    mn_free_js_vals(ctx, axis_vals, axis_fetched);
    if (axis_vals != axis_vals_stack) free(axis_vals);
    if (axes != axes_stack) free(axes);
    if (query != q_stack) free(query);
    return res;
}

/* =========================================================================
   7. StaticIntervalTree DFS Point & Interval Overlap kernels
   ========================================================================= */

static JSValue js_mn_interval_query(JSContext *ctx, int is_interval,
                                    int argc, JSValueConst *argv)
{
    MnTypedView starts_v, ends_v, tree_v, aug_v;
    const double *starts, *ends;
    double q_start = 0.0, q_end = 0.0;
    size_t tree_len, n, stack_cap = 64, stack_len = 0, out_idx = 0;
    uint32_t stack_buf[64];
    uint32_t *stack = stack_buf;
    JSValue out;

    if (argc < (is_interval ? 6 : 5))
        return JS_UNDEFINED;
    if (!JS_IsNumber(argv[4]))
        return JS_UNDEFINED;
    if (JS_ToFloat64(ctx, &q_start, argv[4]))
        return JS_EXCEPTION;
    if (isnan(q_start))
        return JS_UNDEFINED;
    if (is_interval) {
        if (!JS_IsNumber(argv[5]))
            return JS_UNDEFINED;
        if (JS_ToFloat64(ctx, &q_end, argv[5]))
            return JS_EXCEPTION;
        if (isnan(q_end))
            return JS_UNDEFINED;
    } else {
        q_end = q_start;
    }
    if (!mn_get_typed_view(ctx, argv[0], &starts_v) || starts_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !mn_get_typed_view(ctx, argv[1], &ends_v) || ends_v.type != JS_TYPED_ARRAY_FLOAT64 ||
        !mn_get_typed_view(ctx, argv[2], &tree_v) || !mn_is_pointer_typed_view(&tree_v) ||
        !mn_get_typed_view(ctx, argv[3], &aug_v) || !mn_is_pointer_typed_view(&aug_v))
        return JS_UNDEFINED;
    if (starts_v.len != ends_v.len || aug_v.len != starts_v.len)
        return JS_UNDEFINED;

    out = JS_NewArray(ctx);
    if (JS_IsException(out))
        return out;
    n = starts_v.len;
    tree_len = tree_v.len;
    if (n == 0 || tree_len == 0 || mn_tv_get_u32(&tree_v, 0) == 0)
        return out;

    starts = (const double *)starts_v.ptr;
    ends = (const double *)ends_v.ptr;

    stack[stack_len++] = 0;
    while (stack_len > 0) {
        uint32_t bst_idx = stack[--stack_len];
        uint32_t raw_ptr = mn_tv_get_u32(&tree_v, bst_idx);
        uint32_t iv_idx, aug_idx;
        double max_end, s, e;
        size_t left, right;

        if (raw_ptr == 0)
            continue;
        iv_idx = raw_ptr - 1;
        if (iv_idx >= n)
            continue;
        aug_idx = mn_tv_get_u32(&aug_v, iv_idx);
        if (aug_idx >= n)
            continue;
        max_end = ends[aug_idx];
        if (q_start > max_end)
            continue;

        if (stack_len + 2 > stack_cap) {
            size_t nc = stack_cap * 2;
            uint32_t *ns = (stack == stack_buf)
                               ? (uint32_t *)malloc(nc * sizeof(uint32_t))
                               : (uint32_t *)realloc(stack, nc * sizeof(uint32_t));
            if (!ns) {
                if (stack != stack_buf) free(stack);
                JS_FreeValue(ctx, out);
                return JS_ThrowOutOfMemory(ctx);
            }
            if (stack == stack_buf)
                memcpy(ns, stack_buf, stack_len * sizeof(uint32_t));
            stack = ns;
            stack_cap = nc;
        }

        left = (size_t)bst_idx * 2 + 1;
        if (left < tree_len && mn_tv_get_u32(&tree_v, left) != 0)
            stack[stack_len++] = (uint32_t)left;

        s = starts[iv_idx];
        e = ends[iv_idx];
        if (q_end >= s && q_start <= e) {
            if (JS_DefinePropertyValueUint32(ctx, out, (uint32_t)(out_idx++),
                                             JS_NewUint32(ctx, iv_idx), JS_PROP_C_W_E) < 0) {
                if (stack != stack_buf) free(stack);
                JS_FreeValue(ctx, out);
                return JS_EXCEPTION;
            }
        }

        if (q_end < s)
            continue;

        right = (size_t)bst_idx * 2 + 2;
        if (right < tree_len && mn_tv_get_u32(&tree_v, right) != 0)
            stack[stack_len++] = (uint32_t)right;
    }

    if (stack != stack_buf)
        free(stack);
    return out;
}

static JSValue js_mn_interval_point(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_interval_query(ctx, 0, argc, argv);
}

static JSValue js_mn_interval_overlap(JSContext *ctx, JSValueConst this_val,
                                      int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_interval_query(ctx, 1, argc, argv);
}

/* =========================================================================
   8. Damerau-Levenshtein (Lowrance-Wagner for SymSpell) & Levenshtein
   ========================================================================= */

typedef struct {
    uint32_t key_plus1;
    int32_t val;
} MnCharMapSlot;

static int32_t mn_cmap_get(const MnCharMapSlot *slots, size_t mask, uint16_t ch)
{
    uint32_t k = (uint32_t)ch + 1u;
    size_t idx = (k * 2654435761u) & mask;
    for (;;) {
        if (slots[idx].key_plus1 == 0)
            return 0;
        if (slots[idx].key_plus1 == k)
            return slots[idx].val;
        idx = (idx + 1) & mask;
    }
}

static void mn_cmap_set(MnCharMapSlot *slots, size_t mask, uint16_t ch, int32_t val)
{
    uint32_t k = (uint32_t)ch + 1u;
    size_t idx = (k * 2654435761u) & mask;
    for (;;) {
        if (slots[idx].key_plus1 == 0 || slots[idx].key_plus1 == k) {
            slots[idx].key_plus1 = k;
            slots[idx].val = val;
            return;
        }
        idx = (idx + 1) & mask;
    }
}

/* Exact Lowrance-Wagner Damerau-Levenshtein matching mnemonist/symspell.js */
static JSValue js_mn_damerau_levenshtein(JSContext *ctx, JSValueConst this_val,
                                         int argc, JSValueConst *argv)
{
    const uint16_t *src, *tgt;
    size_t m = 0, n = 0, i, j, stride, total;
    int32_t inf, result;
    int32_t h_stack[66 * 66];
    int32_t *H = h_stack;
    int ascii_only = 1;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    src = JS_ToCStringLenUTF16(ctx, &m, argv[0]);
    if (!src)
        return JS_EXCEPTION;
    tgt = JS_ToCStringLenUTF16(ctx, &n, argv[1]);
    if (!tgt) {
        JS_FreeCStringUTF16(ctx, src);
        return JS_EXCEPTION;
    }

    if (m == 0) {
        JS_FreeCStringUTF16(ctx, src);
        JS_FreeCStringUTF16(ctx, tgt);
        return JS_NewInt64(ctx, (int64_t)n);
    }
    if (n == 0) {
        JS_FreeCStringUTF16(ctx, src);
        JS_FreeCStringUTF16(ctx, tgt);
        return JS_NewInt64(ctx, (int64_t)m);
    }

    stride = n + 2;
    if (m + 2 > 0x7fffffff / stride) {
        JS_FreeCStringUTF16(ctx, src);
        JS_FreeCStringUTF16(ctx, tgt);
        return JS_ThrowRangeError(ctx, "strings too long for damerau-levenshtein");
    }
    total = (m + 2) * stride;
    if (total > sizeof(h_stack) / sizeof(h_stack[0])) {
        H = (int32_t *)malloc(total * sizeof(int32_t));
        if (!H) {
            JS_FreeCStringUTF16(ctx, src);
            JS_FreeCStringUTF16(ctx, tgt);
            return JS_ThrowOutOfMemory(ctx);
        }
    }

    for (i = 0; i < m; i++) {
        if (src[i] >= 256) { ascii_only = 0; break; }
    }
    if (ascii_only) {
        for (j = 0; j < n; j++) {
            if (tgt[j] >= 256) { ascii_only = 0; break; }
        }
    }

    inf = (int32_t)(m + n);
    H[0] = inf;
    for (i = 0; i <= m; i++) {
        H[(i + 1) * stride + 0] = inf;
        H[(i + 1) * stride + 1] = (int32_t)i;
    }
    for (j = 0; j <= n; j++) {
        H[0 * stride + (j + 1)] = inf;
        H[1 * stride + (j + 1)] = (int32_t)j;
    }

    if (ascii_only) {
        int32_t sd[256];
        memset(sd, 0, sizeof(sd));
        for (i = 1; i <= m; i++) {
            int32_t db = 0;
            uint16_t sc;
            int32_t *row_prev;
            int32_t *row_cur;
            if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                if (H != h_stack) free(H);
                JS_FreeCStringUTF16(ctx, src);
                JS_FreeCStringUTF16(ctx, tgt);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            sc = src[i - 1];
            row_prev = &H[i * stride];
            row_cur = &H[(i + 1) * stride];
            for (j = 1; j <= n; j++) {
                uint16_t tc = tgt[j - 1];
                int32_t i1 = sd[tc];
                int32_t j1 = db;
                int32_t cost;
                if (sc == tc) {
                    cost = row_prev[j];
                    db = (int32_t)j;
                } else {
                    int32_t a = row_prev[j];
                    int32_t b = row_cur[j];
                    int32_t c = row_prev[j + 1];
                    int32_t mn = a < b ? a : b;
                    if (c < mn) mn = c;
                    cost = mn + 1;
                }
                {
                    int32_t trans = H[(size_t)i1 * stride + (size_t)j1] +
                                    ((int32_t)i - i1 - 1) + 1 + ((int32_t)j - j1 - 1);
                    if (trans < cost) cost = trans;
                }
                row_cur[j + 1] = cost;
            }
            sd[sc] = (int32_t)i;
        }
    } else {
        size_t cap = 64;
        MnCharMapSlot stack_slots[256];
        MnCharMapSlot *slots = stack_slots;
        while (cap < (m + n + 4) * 2 && cap < 131072u)
            cap <<= 1;
        if (cap > 256) {
            slots = (MnCharMapSlot *)calloc(cap, sizeof(MnCharMapSlot));
            if (!slots) {
                if (H != h_stack) free(H);
                JS_FreeCStringUTF16(ctx, src);
                JS_FreeCStringUTF16(ctx, tgt);
                return JS_ThrowOutOfMemory(ctx);
            }
        } else {
            memset(stack_slots, 0, cap * sizeof(MnCharMapSlot));
        }
        for (i = 1; i <= m; i++) {
            int32_t db = 0;
            uint16_t sc;
            int32_t *row_prev;
            int32_t *row_cur;
            if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
                if (slots != stack_slots) free(slots);
                if (H != h_stack) free(H);
                JS_FreeCStringUTF16(ctx, src);
                JS_FreeCStringUTF16(ctx, tgt);
                return JS_ThrowInternalError(ctx, "interrupted");
            }
            sc = src[i - 1];
            row_prev = &H[i * stride];
            row_cur = &H[(i + 1) * stride];
            for (j = 1; j <= n; j++) {
                uint16_t tc = tgt[j - 1];
                int32_t i1 = mn_cmap_get(slots, cap - 1, tc);
                int32_t j1 = db;
                int32_t cost;
                if (sc == tc) {
                    cost = row_prev[j];
                    db = (int32_t)j;
                } else {
                    int32_t a = row_prev[j];
                    int32_t b = row_cur[j];
                    int32_t c = row_prev[j + 1];
                    int32_t mn = a < b ? a : b;
                    if (c < mn) mn = c;
                    cost = mn + 1;
                }
                {
                    int32_t trans = H[(size_t)i1 * stride + (size_t)j1] +
                                    ((int32_t)i - i1 - 1) + 1 + ((int32_t)j - j1 - 1);
                    if (trans < cost) cost = trans;
                }
                row_cur[j + 1] = cost;
            }
            mn_cmap_set(slots, cap - 1, sc, (int32_t)i);
        }
        if (slots != stack_slots)
            free(slots);
    }

    result = H[(m + 1) * stride + (n + 1)];
    if (H != h_stack)
        free(H);
    JS_FreeCStringUTF16(ctx, src);
    JS_FreeCStringUTF16(ctx, tgt);
    return JS_NewInt32(ctx, result);
}

/* Fast O(min(m, n)) space Levenshtein edit distance on UTF-16 code units */
static JSValue js_mn_levenshtein(JSContext *ctx, JSValueConst this_val,
                                 int argc, JSValueConst *argv)
{
    const uint16_t *orig_a, *orig_b;
    const uint16_t *a, *b;
    size_t la = 0, lb = 0, s = 0, i, j;
    int32_t row_stack[256];
    int32_t *row = row_stack;
    int32_t res = 0;
    (void)this_val;

    if (argc < 2 || !JS_IsString(argv[0]) || !JS_IsString(argv[1]))
        return JS_UNDEFINED;
    orig_a = JS_ToCStringLenUTF16(ctx, &la, argv[0]);
    if (!orig_a)
        return JS_EXCEPTION;
    orig_b = JS_ToCStringLenUTF16(ctx, &lb, argv[1]);
    if (!orig_b) {
        JS_FreeCStringUTF16(ctx, orig_a);
        return JS_EXCEPTION;
    }

    a = orig_a;
    b = orig_b;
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

    if (la == 0) {
        res = (int32_t)lb;
        goto done;
    }
    if (lb == 0) {
        res = (int32_t)la;
        goto done;
    }

    /* Ensure b is the shorter string for O(min(m, n)) row size */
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
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowOutOfMemory(ctx);
        }
    }

    for (j = 0; j <= lb; j++)
        row[j] = (int32_t)j;

    for (i = 1; i <= la; i++) {
        int32_t prev_diag;
        uint16_t ca;
        if ((i & 255u) == 0u && qjs_rt_is_interrupted(ctx)) {
            if (row != row_stack) free(row);
            JS_FreeCStringUTF16(ctx, orig_a);
            JS_FreeCStringUTF16(ctx, orig_b);
            return JS_ThrowInternalError(ctx, "interrupted");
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

done:
    JS_FreeCStringUTF16(ctx, orig_a);
    JS_FreeCStringUTF16(ctx, orig_b);
    return JS_NewInt32(ctx, res);
}

/* =========================================================================
   9. StaticDisjointSet init & mapping kernels
   ========================================================================= */

static JSValue js_mn_disjoint_init(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    MnTypedView v;
    size_t i;
    (void)this_val;

    if (argc < 1 || !mn_get_typed_view(ctx, argv[0], &v) || !mn_is_pointer_typed_view(&v))
        return JS_FALSE;
    for (i = 0; i < v.len; i++)
        mn_tv_set_u32(&v, i, (uint32_t)i);
    return JS_TRUE;
}

static JSValue js_mn_disjoint_mapping(JSContext *ctx, JSValueConst this_val,
                                      int argc, JSValueConst *argv)
{
    MnTypedView parents_v, out_v;
    uint32_t *root_to_id;
    uint32_t next_id = 0;
    size_t i, n;
    (void)this_val;

    if (argc < 2 || !mn_get_typed_view(ctx, argv[0], &parents_v) || !mn_is_pointer_typed_view(&parents_v) ||
        !mn_get_typed_view(ctx, argv[1], &out_v) || !mn_is_pointer_typed_view(&out_v) ||
        parents_v.len != out_v.len || mn_views_overlap(&parents_v, &out_v))
        return JS_FALSE;
    n = parents_v.len;
    if (n == 0)
        return JS_TRUE;

    root_to_id = (uint32_t *)malloc(n * sizeof(uint32_t));
    if (!root_to_id)
        return JS_ThrowOutOfMemory(ctx);
    memset(root_to_id, 0xff, n * sizeof(uint32_t)); /* UINT32_MAX = unassigned */

    for (i = 0; i < n; i++) {
        uint32_t y = (uint32_t)i;
        uint32_t x = y;
        size_t steps = 0;
        for (;;) {
            uint32_t c = mn_tv_get_u32(&parents_v, y);
            if (c >= n || ++steps > n) {
                free(root_to_id);
                return JS_FALSE;
            }
            if (y == c)
                break;
            y = c;
        }
        /* Path compression */
        steps = 0;
        for (;;) {
            uint32_t p = mn_tv_get_u32(&parents_v, x);
            if (p == y || ++steps > n)
                break;
            mn_tv_set_u32(&parents_v, x, y);
            x = p;
        }
        if (root_to_id[y] == 0xffffffffu)
            root_to_id[y] = next_id++;
        mn_tv_set_u32(&out_v, i, root_to_id[y]);
    }
    free(root_to_id);
    return JS_TRUE;
}

/* =========================================================================
   10. Numeric Heap Top-K (nsmallest / nlargest) on TypedArrays
   ========================================================================= */

static void mn_f64_sift_down_extreme(double *h, size_t n, size_t i, int is_max_heap)
{
    for (;;) {
        size_t left = 2 * i + 1;
        size_t right = left + 1;
        size_t best = i;
        if (is_max_heap) {
            if (left < n && h[left] > h[best]) best = left;
            if (right < n && h[right] > h[best]) best = right;
        } else {
            if (left < n && h[left] < h[best]) best = left;
            if (right < n && h[right] < h[best]) best = right;
        }
        if (best == i)
            break;
        {
            double tmp = h[i];
            h[i] = h[best];
            h[best] = tmp;
        }
        i = best;
    }
}

static JSValue js_mn_heap_topk(JSContext *ctx, int want_largest, int argc, JSValueConst *argv)
{
    MnTypedView src, dst;
    int64_t k64 = 0;
    size_t k, i;
    double *buf;
    JSValue len_arg, out;

    if (argc < 2)
        return JS_UNDEFINED;
    if (JS_ToInt64(ctx, &k64, argv[1]))
        return JS_EXCEPTION;
    if (k64 <= 0)
        return JS_UNDEFINED;
    if (!mn_get_typed_view(ctx, argv[0], &src) || src.len == 0)
        return JS_UNDEFINED;
    if (mn_tv_has_nan(&src, 0, src.len))
        return JS_UNDEFINED;

    if ((uint64_t)k64 >= (uint64_t)src.len)
        k = src.len;
    else
        k = (size_t)k64;

    len_arg = JS_NewInt64(ctx, (int64_t)k);
    out = JS_NewTypedArray(ctx, 1, &len_arg, (JSTypedArrayEnum)src.type);
    JS_FreeValue(ctx, len_arg);
    if (JS_IsException(out))
        return out;
    if (!mn_get_typed_view(ctx, out, &dst) || dst.len != k) {
        JS_FreeValue(ctx, out);
        return JS_UNDEFINED;
    }

    if (k == 1) {
        double best = mn_tv_get_f64(&src, 0);
        for (i = 1; i < src.len; i++) {
            double v = mn_tv_get_f64(&src, i);
            if (want_largest ? (v > best) : (v < best))
                best = v;
        }
        mn_tv_set_f64(&dst, 0, best);
        return out;
    }

    if (k == src.len) {
        memcpy(dst.ptr, src.ptr, k * src.bpe);
        mn_introsort_tv(&dst, 0, k, mn_log2_depth(k));
        if (want_largest) {
            for (i = 0; i < k / 2; i++) {
                double a = mn_tv_get_f64(&dst, i);
                double b = mn_tv_get_f64(&dst, k - 1 - i);
                mn_tv_set_f64(&dst, i, b);
                mn_tv_set_f64(&dst, k - 1 - i, a);
            }
        }
        return out;
    }

    buf = (double *)malloc(k * sizeof(double));
    if (!buf) {
        JS_FreeValue(ctx, out);
        return JS_ThrowOutOfMemory(ctx);
    }
    for (i = 0; i < k; i++)
        buf[i] = mn_tv_get_f64(&src, i);

    /* For nsmallest keep a max-heap of size k; for nlargest keep a min-heap of size k. */
    {
        int is_max_heap = !want_largest;
        size_t start = k / 2;
        while (start > 0) {
            start--;
            mn_f64_sift_down_extreme(buf, k, start, is_max_heap);
        }
        for (i = k; i < src.len; i++) {
            double v = mn_tv_get_f64(&src, i);
            if (want_largest ? (v > buf[0]) : (v < buf[0])) {
                buf[0] = v;
                mn_f64_sift_down_extreme(buf, k, 0, is_max_heap);
            }
        }
        /* Extract sorted order: nsmallest -> ascending, nlargest -> descending */
        for (i = k; i > 0; i--) {
            mn_tv_set_f64(&dst, i - 1, buf[0]);
            buf[0] = buf[i - 1];
            mn_f64_sift_down_extreme(buf, i - 1, 0, is_max_heap);
        }
    }
    free(buf);
    return out;
}

static JSValue js_mn_heap_nsmallest(JSContext *ctx, JSValueConst this_val,
                                    int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_heap_topk(ctx, 0, argc, argv);
}

static JSValue js_mn_heap_nlargest(JSContext *ctx, JSValueConst this_val,
                                   int argc, JSValueConst *argv)
{
    (void)this_val;
    return js_mn_heap_topk(ctx, 1, argc, argv);
}

/* =========================================================================
   11. Registration on globalThis.__qjs_mn_accel (deleted after prelude init)
   ========================================================================= */

void mn_accel_install(JSContext *ctx, JSValueConst global)
{
    JSValue obj = JS_NewObjectProto(ctx, JS_NULL);
    if (JS_IsException(obj)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return;
    }

    JS_SetPropertyStr(ctx, obj, "popcount32", JS_NewCFunction(ctx, js_mn_popcount32, "popcount32", 1));
    JS_SetPropertyStr(ctx, obj, "bitsetRank", JS_NewCFunction(ctx, js_mn_bitset_rank, "bitsetRank", 2));
    JS_SetPropertyStr(ctx, obj, "bitsetSelect", JS_NewCFunction(ctx, js_mn_bitset_select, "bitsetSelect", 3));
    JS_SetPropertyStr(ctx, obj, "murmurhash3", JS_NewCFunction(ctx, js_mn_murmurhash3, "murmurhash3", 2));
    JS_SetPropertyStr(ctx, obj, "bloomAdd", JS_NewCFunction(ctx, js_mn_bloom_add, "bloomAdd", 3));
    JS_SetPropertyStr(ctx, obj, "bloomTest", JS_NewCFunction(ctx, js_mn_bloom_test, "bloomTest", 3));
    JS_SetPropertyStr(ctx, obj, "inplaceQuickSort", JS_NewCFunction(ctx, js_mn_inplace_quicksort, "inplaceQuickSort", 3));
    JS_SetPropertyStr(ctx, obj, "inplaceQuickSortIndices", JS_NewCFunction(ctx, js_mn_inplace_quicksort_indices, "inplaceQuickSortIndices", 4));
    JS_SetPropertyStr(ctx, obj, "binarySearch", JS_NewCFunction(ctx, js_mn_binary_search, "binarySearch", 4));
    JS_SetPropertyStr(ctx, obj, "lowerBound", JS_NewCFunction(ctx, js_mn_lower_bound, "lowerBound", 4));
    JS_SetPropertyStr(ctx, obj, "upperBound", JS_NewCFunction(ctx, js_mn_upper_bound, "upperBound", 4));
    JS_SetPropertyStr(ctx, obj, "lowerBoundIndices", JS_NewCFunction(ctx, js_mn_lower_bound_indices, "lowerBoundIndices", 5));
    JS_SetPropertyStr(ctx, obj, "suffixArrayFromString", JS_NewCFunction(ctx, js_mn_sa_from_string, "suffixArrayFromString", 1));
    JS_SetPropertyStr(ctx, obj, "suffixArrayFromInt32", JS_NewCFunction(ctx, js_mn_sa_from_int32, "suffixArrayFromInt32", 3));
    JS_SetPropertyStr(ctx, obj, "gsaLcsString", JS_NewCFunction(ctx, js_mn_gsa_lcs_string, "gsaLcsString", 3));
    JS_SetPropertyStr(ctx, obj, "kdtreeBuild", JS_NewCFunction(ctx, js_mn_kd_build, "kdtreeBuild", 6));
    JS_SetPropertyStr(ctx, obj, "kdtreeNearest", JS_NewCFunction(ctx, js_mn_kd_nearest, "kdtreeNearest", 6));
    JS_SetPropertyStr(ctx, obj, "kdtreeKNN", JS_NewCFunction(ctx, js_mn_kd_knn, "kdtreeKNN", 7));
    JS_SetPropertyStr(ctx, obj, "kdtreeLinearKNN", JS_NewCFunction(ctx, js_mn_kd_linear_knn, "kdtreeLinearKNN", 5));
    JS_SetPropertyStr(ctx, obj, "intervalTreePoint", JS_NewCFunction(ctx, js_mn_interval_point, "intervalTreePoint", 5));
    JS_SetPropertyStr(ctx, obj, "intervalTreeOverlap", JS_NewCFunction(ctx, js_mn_interval_overlap, "intervalTreeOverlap", 6));
    JS_SetPropertyStr(ctx, obj, "damerauLevenshtein", JS_NewCFunction(ctx, js_mn_damerau_levenshtein, "damerauLevenshtein", 2));
    JS_SetPropertyStr(ctx, obj, "levenshtein", JS_NewCFunction(ctx, js_mn_levenshtein, "levenshtein", 2));
    JS_SetPropertyStr(ctx, obj, "disjointSetInit", JS_NewCFunction(ctx, js_mn_disjoint_init, "disjointSetInit", 1));
    JS_SetPropertyStr(ctx, obj, "disjointSetMapping", JS_NewCFunction(ctx, js_mn_disjoint_mapping, "disjointSetMapping", 2));
    JS_SetPropertyStr(ctx, obj, "heapNSmallest", JS_NewCFunction(ctx, js_mn_heap_nsmallest, "heapNSmallest", 2));
    JS_SetPropertyStr(ctx, obj, "heapNLargest", JS_NewCFunction(ctx, js_mn_heap_nlargest, "heapNLargest", 2));

    JS_SetPropertyStr(ctx, global, "__qjs_mn_accel", obj);
}

