/* yomgui_accel.h declares native C99 hot-path kernels for the embedded
   Yomgui ecosystem libraries (talisman, graphology, pandemonium, obliterator)
   inside QuickJS script runtimes.
   Zero host I/O, zero global mutable state, thread-safe and re-entrant. */
#ifndef INDIRECT_QJS_YOMGUI_ACCEL_H
#define INDIRECT_QJS_YOMGUI_ACCEL_H

#include "quickjs.h"

/* yomgui_accel_install binds the internal __qjs_yomgui_accel object on global
   before runtime_prelude.js runs (qjs_rt_new ONLY, never qjs_new / EvalModule).
   The caller deletes __qjs_yomgui_accel from global immediately after prelude
   initialization so user code cannot inspect or tamper with it. */
void yomgui_accel_install(JSContext *ctx, JSValueConst global);

#endif /* INDIRECT_QJS_YOMGUI_ACCEL_H */
