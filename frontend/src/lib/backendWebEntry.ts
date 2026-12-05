import type * as BackendWebModule from "./backendWeb";

/**
 * The web backend module when it is bundled into the entry chunk, or null when
 * backend.ts must load it with a dynamic import().
 *
 * This default (desktop Wails build, dev server, tests) is null, so the desktop
 * bundle never contains backendWeb. The web build (vite --mode web) aliases this
 * module to backendWebEntry.web.ts, which imports backendWeb statically: the
 * deployed app then has no second backendWeb-*.js request that could stall in
 * the browser's module map and block every same-tab retry.
 */
export const bundledWebBackend: typeof BackendWebModule | null = null;
