import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
// The order matters: the theme, the design system's parts, then the application's own.
import './theme.css';
import './styles.css';
import './app.css';

const root = document.getElementById('root');
if (root) {
  createRoot(root).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
