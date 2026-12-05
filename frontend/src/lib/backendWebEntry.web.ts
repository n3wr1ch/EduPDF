import * as BackendWebModule from "./backendWeb";

/**
 * Web build (vite --mode web) replacement for backendWebEntry.ts: the web
 * backend is part of the entry chunk, so getBackend() needs no network request.
 */
export const bundledWebBackend: typeof BackendWebModule | null = BackendWebModule;
