import { registerHooks } from "node:module";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath, pathToFileURL } from "node:url";
import { dirname, resolve } from "node:path";

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (
      (specifier.startsWith("./") || specifier.startsWith("../"))
      && context.parentURL?.startsWith("file://")
    ) {
      const baseDir = dirname(fileURLToPath(context.parentURL));
      const direct = resolve(baseDir, specifier);
      if (specifier.endsWith(".json") && existsSync(direct)) {
        return {
          url: pathToFileURL(direct).href,
          format: "module",
          shortCircuit: true,
        };
      }
      const withTs = `${direct}.ts`;
      if (!specifier.endsWith(".ts") && !specifier.endsWith(".mjs") && !specifier.endsWith(".js") && existsSync(withTs)) {
        return {
          url: pathToFileURL(withTs).href,
          shortCircuit: true,
        };
      }
    }
    return nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url.endsWith(".json") && url.startsWith("file://")) {
      const text = readFileSync(fileURLToPath(url), "utf8");
      return {
        format: "module",
        source: `export default ${text};`,
        shortCircuit: true,
      };
    }
    return nextLoad(url, context);
  },
});
