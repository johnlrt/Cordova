import adapter from '@sveltejs/adapter-static';
import { sveltekit } from '@sveltejs/kit/vite';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';
import { defineConfig } from 'vite';

export default defineConfig({
	plugins: [
		sveltekit({
			preprocess: vitePreprocess(),
			alias: {
				$lib: 'src/lib'
			},
			adapter: adapter({
				pages: 'build',
				assets: 'build',
				fallback: 'index.html',
				precompress: false,
				strict: false
			})
		})
	],
	server: {
		proxy: {
			'/api': { target: 'https://127.0.0.1:8443', ws: true, changeOrigin: true, secure: false },
			'/v1': { target: 'https://127.0.0.1:8443', changeOrigin: true, secure: false }
		}
	}
});
