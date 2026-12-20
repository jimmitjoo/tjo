import '../css/app.css'
import type { ComponentType } from 'react'
import { createRoot } from 'react-dom/client'
import { createInertiaApp, router } from '@inertiajs/react'

type PageModule = { default: ComponentType<Record<string, unknown>> }

const pages = import.meta.glob<PageModule>('./pages/**/*.tsx', { eager: true })

let csrfToken =
  document.querySelector<HTMLMetaElement>('meta[name="csrf_token"]')?.content ?? ''

router.on('navigate', (event) => {
  const next = event.detail.page.props.csrf_token
  if (typeof next === 'string' && next.length > 0) {
    csrfToken = next
  }
})

router.on('before', (event) => {
  if (csrfToken) {
    event.detail.visit.headers['X-CSRF-Token'] = csrfToken
  }
})

createInertiaApp({
  // Disable Inertia's injected inline <style> tag so strict production CSP
  // (style-src 'self') holds without 'unsafe-inline'.
  progress: { includeCSS: false },
  resolve: (name) => {
    const mod = pages[`./pages/${name}.tsx`]
    if (!mod) {
      throw new Error(`Unknown Inertia page: ${name}`)
    }
    return mod.default
  },
  setup({ el, App, props }) {
    const initial = props.initialPage.props.csrf_token
    if (typeof initial === 'string' && initial.length > 0) {
      csrfToken = initial
    }
    createRoot(el).render(<App {...props} />)
  },
})
