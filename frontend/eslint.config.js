import js from '@eslint/js'
import globals from 'globals'
import reactHooks from 'eslint-plugin-react-hooks'
import reactRefresh from 'eslint-plugin-react-refresh'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

// Imports in src/ only point down: pages -> components -> lib, seo -> hooks -> auth.
// components/ui is lower still: plain controls that know nothing about the CMS.
// `import()` is checked too, because pages are loaded with lazy().
const restrictImports = (files, regex, message) => ({
  files,
  rules: {
    'no-restricted-imports': ['error', { patterns: [{ regex, message }] }],
    'no-restricted-syntax': ['error', {
      selector: `ImportExpression[source.value=/${regex.replaceAll('/', '\\/')}/]`,
      message,
    }],
  },
})
const mayNotImport = (files, folders, message) =>
  restrictImports(files, `^(\\.{1,2}|@)/(.*/)?(${folders.join('|')})(/|$)`, message)

export default defineConfig([
  globalIgnores(['dist', '.stryker-tmp', 'reports']),
  {
    files: ['**/*.{ts,tsx}'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      reactHooks.configs.flat.recommended,
      reactRefresh.configs.vite,
    ],
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
    },
  },
  mayNotImport(['src/components/**'], ['pages'],
    'A component must not import a page. Move the shared part into src/components or src/lib.'),
  // After src/components/**: for these files it replaces that entry. Anything
  // outside the folder except src/lib is refused, so ../Sidebar is caught too.
  restrictImports(['src/components/ui/**'], '^(\\.\\.|@)/(?!(\\.\\./)*lib(/|$)|components/ui(/|$))',
    'components/ui holds plain controls and may import only src/lib: pass data and callbacks in as props.'),
  mayNotImport(['src/lib/**', 'src/seo/**'], ['pages', 'components'],
    'src/lib and src/seo sit below the UI: move what you need down into src/lib.'),
  mayNotImport(['src/hooks/**'], ['pages', 'components', 'lib', 'seo'],
    'src/lib imports src/hooks, so a hook must not import back up from it or the UI.'),
  mayNotImport(['src/auth/**'], ['pages', 'components', 'lib', 'seo', 'hooks'],
    'src/auth is the bottom layer: everything imports it, so it imports nothing above it.'),
])
