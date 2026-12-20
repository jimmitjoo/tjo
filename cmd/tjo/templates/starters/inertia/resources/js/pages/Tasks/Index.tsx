import type { FormEvent } from 'react'
import { Link, router, useForm } from '@inertiajs/react'

type Task = {
  id: number
  title: string
  done: boolean
}

type Stats = {
  total: number
  done: number
}

type Props = {
  appName: string
  tasks: Task[]
  stats: Stats
  flash?: string
  errors?: Record<string, string>
}

export default function TasksIndex({ appName, tasks, stats, flash, errors }: Props) {
  const { data, setData, post, processing, reset } = useForm({ title: '' })

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault()
    post('/tasks', {
      preserveScroll: true,
      onSuccess: () => reset('title'),
    })
  }

  return (
    <main className="shell">
      <header className="topbar">
        <Link href="/" className="brand">{appName}</Link>
        <nav className="nav">
          <Link href="/tasks">Tasks</Link>
          <a href="/logout">Log out</a>
        </nav>
      </header>

      <section className="card">
        <h1>Tasks</h1>

        {flash && <div className="flash" role="status">{flash}</div>}

        <form className="task-form" onSubmit={handleSubmit}>
          <input
            type="text"
            name="title"
            value={data.title}
            onChange={(e) => setData('title', e.target.value)}
            placeholder="Add a task..."
            aria-label="Task title"
          />
          <button type="submit" className="btn btn-primary" disabled={processing}>
            Add task
          </button>
        </form>
        {errors?.title && (
          <p className="field-error" role="alert">{errors.title}</p>
        )}

        <div className="stats-row">
          <span data-testid="task-stats">
            {stats.done} of {stats.total} completed
          </span>
          <button
            type="button"
            className="btn"
            onClick={() => router.reload({ only: ['stats'] })}
          >
            Refresh stats
          </button>
        </div>

        <ul className="task-list">
          {tasks.map((task) => (
            <li key={task.id} className="task-item">
              <span className={task.done ? 'task-done' : ''}>{task.title}</span>
              <div className="task-actions">
                <button
                  type="button"
                  className="btn"
                  onClick={() => router.patch(`/tasks/${task.id}`, {}, { preserveScroll: true })}
                >
                  {task.done ? 'Undo' : 'Done'}
                </button>
                <button
                  type="button"
                  className="btn btn-danger"
                  onClick={() => router.delete(`/tasks/${task.id}`, { preserveScroll: true })}
                >
                  Delete
                </button>
              </div>
            </li>
          ))}
        </ul>
      </section>
    </main>
  )
}
