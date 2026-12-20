import { Link } from '@inertiajs/react'

type Props = {
  appName: string
  auth?: {
    authenticated: boolean
    user_id: number
  }
}

export default function Home({ appName, auth }: Props) {
  return (
    <main className="shell">
      <header className="topbar">
        <Link href="/" className="brand">{appName}</Link>
        <nav className="nav">
          {auth?.authenticated ? (
            <>
              <Link href="/tasks">Tasks</Link>
              <a href="/logout">Log out</a>
            </>
          ) : (
            <>
              <a href="/login">Log in</a>
              <a href="/register">Register</a>
            </>
          )}
        </nav>
      </header>

      <section className="card">
        <h1>Welcome to {appName}</h1>
        <p>
          Server-side routing with Go and Tjo, client components with React and
          Inertia, and production-CSP assets with Vite.
        </p>
        {auth?.authenticated ? (
          <p>
            <Link href="/tasks">Open your tasks</Link>
          </p>
        ) : (
          <p>
            <a href="/login">Sign in</a> or <a href="/register">create an account</a> to manage your tasks.
          </p>
        )}
      </section>
    </main>
  )
}
