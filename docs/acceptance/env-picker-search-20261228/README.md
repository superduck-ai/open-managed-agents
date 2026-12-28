# Environment picker search fix evidence

- Baseline revision: `deb97c81`
- Changed revision: `agent/fix-env-picker-search-546fa7635e04`
- Scenario: zh-CN, dark theme, 1280×900 viewport, Session create dialog → Environment selector, isolated fixture API with 105 active environments across two pages (100 + 5).
- `before-open.png` / `after-open.png`: baseline renders the `选择环境` placeholder copy as a list row; changed lists environments only.
- `before-search.png` / `after-search.png`: searching `zebra-last` (environment 105, on the second API page) returns no match on baseline; changed loads both pages and returns that environment.
