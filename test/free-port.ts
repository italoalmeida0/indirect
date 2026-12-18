import { createServer } from "node:net";

const reservedPorts = new Map<number, number>();
const RESERVATION_TTL_MS = 5_000;

function pruneExpiredReservations(now: number): void {
  for (const [port, ts] of reservedPorts) {
    if (now - ts >= RESERVATION_TTL_MS) reservedPorts.delete(port);
  }
}

/** Returns a free TCP port on 127.0.0.1. Test suites use this instead of
 * hardcoded ports so two concurrent `bun test` runs (or concurrent tests
 * inside the same process) can never collide on bind. */
export async function findFreePort(): Promise<number> {
  for (;;) {
    const port = await new Promise<number>((resolve, reject) => {
      const srv = createServer();
      srv.on("error", reject);
      srv.listen(0, "127.0.0.1", () => {
        const addr = srv.address();
        if (typeof addr === "object" && addr) {
          const p = addr.port;
          srv.close(() => resolve(p));
        } else {
          srv.close(() => reject(new Error("no address")));
        }
      });
    });
    // In Docker containers, 127.0.0.11:41019 is often bound to internal DNS;
    // skip it so Bun.serve (binding 0.0.0.0) never hits EADDRINUSE.
    if (port === 41019) continue;
    const now = Date.now();
    pruneExpiredReservations(now);
    if (reservedPorts.has(port)) continue;
    reservedPorts.set(port, now);
    return port;
  }
}
