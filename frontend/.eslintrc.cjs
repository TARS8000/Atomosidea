// ESLint 8 (legacy eslintrc) configuration.
module.exports = {
  root: true,
  env: { browser: true, es2020: true, node: true },
  extends: [
    'eslint:recommended',
    'plugin:@typescript-eslint/recommended',
    'plugin:react-hooks/recommended',
  ],
  ignorePatterns: ['.next', 'node_modules', '.eslintrc.cjs', 'next-env.d.ts'],
  parser: '@typescript-eslint/parser',
  rules: {
    // 既存コードの catch (err: any) 等が多数あるため、現状は無効化している
    '@typescript-eslint/no-explicit-any': 'off',
  },
};
