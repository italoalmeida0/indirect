import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import solidPlugin from "../plugins/solid-plugin";
import iconifyPlugin from "../plugins/iconify-solid-plugin";

/** Drive the real components against controlled snapshots and the built app theme. */
export async function serveInventoryFixture(name: "plugins" | "mode-skills") {
  const dist = join(import.meta.dir, "../dist/assets");
  const css = readdirSync(dist).filter((file) => file.endsWith(".css")).sort()
    .map((file) => readFileSync(join(dist, file), "utf8")).join("\n");
  if (!css) throw new Error("Run bun run build:web before the browser checks");
  const bundle = await Bun.build({
    entrypoints: [join(import.meta.dir, `../test/fixtures/indirect-${name}-ui.tsx`)],
    target: "browser",
    plugins: [iconifyPlugin, solidPlugin],
  });
  if (!bundle.success) throw new Error(bundle.logs.join("\n"));
  return Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (req) => new URL(req.url).pathname === "/bundle.js"
      ? new Response(bundle.outputs[0])
      : new Response(
          `<!doctype html><html data-theme="dark" data-density="compact" data-indirect-code><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><style>${css}</style></head><body><div id="root"></div><script type="module" src="/bundle.js"></script></body></html>`,
          { headers: { "Content-Type": "text/html" } },
        ),
  });
}
