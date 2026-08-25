#!/usr/bin/env node
// Precompress text assets in a build output directory so the server can serve
// gzip/brotli siblings without compressing on every request.
// Usage: node scripts/precompress-dist.mjs <distDir>
import { readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { extname, join } from "node:path";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";

const COMPRESSIBLE_EXTENSIONS = new Set([".js", ".css", ".html", ".svg", ".json", ".webmanifest", ".txt", ".map", ".xml"]);
// Tiny files gain nothing worth the extra embedded bytes.
const MIN_SIZE_BYTES = 1024;

const distDir = process.argv[2];
if (!distDir) {
  console.error("usage: node scripts/precompress-dist.mjs <distDir>");
  process.exit(1);
}

const walk = (dir) => {
  const files = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...walk(full));
    } else if (entry.isFile()) {
      files.push(full);
    }
  }
  return files;
};

let count = 0;
let rawTotal = 0;
let gzTotal = 0;
let brTotal = 0;
for (const file of walk(distDir)) {
  const ext = extname(file);
  if (!COMPRESSIBLE_EXTENSIONS.has(ext) || file.endsWith(".gz") || file.endsWith(".br")) {
    continue;
  }
  if (statSync(file).size < MIN_SIZE_BYTES) {
    continue;
  }
  const raw = readFileSync(file);
  const gz = gzipSync(raw, { level: constants.Z_BEST_COMPRESSION });
  const br = brotliCompressSync(raw, {
    params: {
      [constants.BROTLI_PARAM_QUALITY]: constants.BROTLI_MAX_QUALITY,
      [constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
    },
  });
  if (gz.length < raw.length) {
    writeFileSync(`${file}.gz`, gz);
    gzTotal += gz.length;
  }
  if (br.length < raw.length) {
    writeFileSync(`${file}.br`, br);
    brTotal += br.length;
  }
  rawTotal += raw.length;
  count += 1;
}

console.log(
  `precompressed ${count} files: raw ${(rawTotal / 1024).toFixed(0)}KB, gzip ${(gzTotal / 1024).toFixed(0)}KB, brotli ${(brTotal / 1024).toFixed(0)}KB`,
);
