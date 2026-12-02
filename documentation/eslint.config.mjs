import js from '@eslint/js';
import {defineConfig} from 'eslint/config';
import globals from 'globals';
import ts from 'typescript-eslint';

export default defineConfig([
  { ignores: ['**/node_modules/**', '.astro/**', 'dist/**', 'public/generated/**', 'src/content/docs/generated/**'] },
  {
    files: ['**/*.mjs'],
    rules: js.configs.recommended.rules,
    languageOptions: { globals: globals.nodeBuiltin },
  },
  {
    files: ['src/**/*.ts'],
    extends: [js.configs.recommended, ts.configs.recommended],
  },
]);
