import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createBrowserRouter, RouterProvider } from 'react-router';
import { publicRecordRoutes, routes } from './routes';
import { registerServiceWorker } from './lib/pwa';
import { captureInstallPrompt } from './lib/install';
import './styles.css';

const queryClient = new QueryClient();
// The public record is served at /r/:token (caddy), not under /app.
const publicRecord = window.location.pathname.startsWith('/r/');
const router = publicRecord ? createBrowserRouter(publicRecordRoutes) : createBrowserRouter(routes, { basename: '/app' });

const root = document.getElementById('root');
if (!root) throw new Error('missing #root');

createRoot(root).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
);

captureInstallPrompt();

window.addEventListener('load', () => {
  if (publicRecord) return;
  void registerServiceWorker(import.meta.env.PROD, 'serviceWorker' in navigator ? navigator.serviceWorker : undefined);
});
