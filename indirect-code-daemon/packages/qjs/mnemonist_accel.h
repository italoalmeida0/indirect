/* mnemonist_accel.h declares native C hot-path kernels for the embedded
   mnemonist data structures library inside QuickJS script runtimes.
   Zero host I/O, zero global mutable state, thread-safe and re-entrant. */
#ifndef INDIRECT_QJS_MNEMONIST_ACCEL_H
#define INDIRECT_QJS_MNEMONIST_ACCEL_H

#include "quickjs.h"

/* mn_accel_install binds the internal __qjs_mn_accel object on global before
   runtime_prelude.js runs. The caller deletes __qjs_mn_accel from global
   immediately after prelude initialization so user code cannot tamper with it. */
void mn_accel_install(JSContext *ctx, JSValueConst global);

#endif /* INDIRECT_QJS_MNEMONIST_ACCEL_H */
