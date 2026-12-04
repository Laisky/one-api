import type { Plugin } from 'vite';

// Bound work even if a future route adds a large shared dependency.
const MAX_ROUTE_BYTES = 512 * 1024; // Uncompressed JavaScript.
const MAX_ROUTE_FILES = 6;
const ROUTE_MODULES = {
  '/models': '/src/pages/models/ModelsPage.tsx',
  '/tools': '/src/pages/tools/ToolsPage.tsx',
  '/status': '/src/pages/status/StatusPage.tsx',
  '/about': '/src/pages/about/AboutPage.tsx',
} as const;

/** routePrefetch emits build-specific asset hints for a small set of public primary navigation routes. */
export function routePrefetch(): Plugin {
  return {
    name: 'one-api-route-prefetch',
    apply: 'build',
    transformIndexHtml: {
      order: 'post',
      handler(_, { bundle, chunk: entry }) {
        if (!bundle || !entry) return;

        /** collectAssets gathers a chunk's static JavaScript graph, excluding CSS and dynamic imports. */
        function collectAssets(file: string, assets: Set<string>) {
          if (assets.has(file)) return;
          const chunk = bundle?.[file];
          if (chunk?.type !== 'chunk') return;
          assets.add(file);
          for (const dependency of chunk.imports) collectAssets(dependency, assets);
        }

        /** findDynamicChunk returns the emitted dynamic entry for a Modern source file. */
        function findDynamicChunk(source: string) {
          return Object.values(bundle!).find((item) => item.type === 'chunk'
            && item.isDynamicEntry && item.facadeModuleId?.replaceAll('\\', '/').endsWith(source));
        }

        const initialAssets = new Set<string>();
        collectAssets(entry.fileName, initialAssets);
        // The entry always mounts the React shell after bounded browser-reporting setup.
        const shell = findDynamicChunk('/src/browser-app.tsx');
        if (shell) collectAssets(shell.fileName, initialAssets);

        const routes = Object.fromEntries(Object.entries(ROUTE_MODULES).map(([route, source]) => {
          const page = findDynamicChunk(source);
          if (!page) throw new Error(`Cannot find lazy route chunk for ${route}`);
          const assets = new Set<string>();
          collectAssets(page.fileName, assets);
          const selected: string[] = [];
          let bytes = 0;
          for (const file of assets) {
            if (initialAssets.has(file)) continue;
            const chunk = bundle[file];
            if (chunk.type !== 'chunk') continue;
            const size = Buffer.byteLength(chunk.code);
            if (bytes + size > MAX_ROUTE_BYTES) {
              if (file === page.fileName) break;
              continue;
            }
            selected.push(file);
            bytes += size;
            if (selected.length === MAX_ROUTE_FILES) break;
          }
          return [route, selected];
        }));

        // Inert data only, using filenames from this exact build; no extra manifest request.
        return [{
          tag: 'script',
          attrs: { id: 'one-api-route-assets', type: 'application/json' },
          children: JSON.stringify(routes).replaceAll('<', '\\u003c'),
          injectTo: 'head',
        }];
      },
    },
  };
}
