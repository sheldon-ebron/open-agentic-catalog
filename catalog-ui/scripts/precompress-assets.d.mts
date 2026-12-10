import type { Plugin } from "vite";

export const gzipAssetDirectory: string;
export function isCompressibleAsset(name: string): boolean;
export function precompressAssets(): Plugin;
