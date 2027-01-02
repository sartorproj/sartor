import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import '@fontsource-variable/instrument-sans'
import '@fontsource-variable/jetbrains-mono'
import './index.css'
import App from './App.tsx'

const root = createRoot(document.getElementById('root')!)

// The condition is known when the UI is built, so the page isn't part of a production build.
if ((import.meta.env.DEV || import.meta.env.MODE === 'mock') && location.pathname === '/dev/components') {
  const { default: ComponentPage } = await import('./dev/ComponentPage.tsx')
  const { ThemeProvider } = await import('./components/ThemeProvider.tsx')
  root.render(
    <StrictMode>
      <ThemeProvider>
        <ComponentPage />
      </ThemeProvider>
    </StrictMode>,
  )
} else {
  root.render(
    <StrictMode>
      <App />
    </StrictMode>,
  )
}
