import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App, prefetchInitialBootstrap } from './app/App';
import { initializeLocale, resolveInitialLocale } from './shared/i18n';
import { initializeTheme } from './shared/theme/ThemeProvider';
import '@fontsource-variable/geist/index.css';
import '@fontsource-variable/geist-mono/index.css';
import './styles.css';

initializeTheme();
initializeLocale();
void prefetchInitialBootstrap();

void resolveInitialLocale().then((resolvedLocale) => {
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      <App initialLocale={resolvedLocale} />
    </StrictMode>,
  );
});
