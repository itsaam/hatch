import { useState } from 'react'

export default function EmailCapture() {
  const [state, setState] = useState('idle')
  const apiUrl = document.querySelector('meta[name="hatch-api-base"]')?.content ||
    import.meta.env.VITE_API_URL || 'http://localhost:8080'

  async function subscribe(event) {
    event.preventDefault()
    const email = new FormData(event.currentTarget).get('email')
    setState('loading')
    try {
      const response = await fetch(apiUrl + '/api/subscribe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email }),
      })
      setState(response.ok ? 'success' : response.status === 400 ? 'invalid' : 'error')
    } catch {
      setState('error')
    }
  }

  if (state === 'success') return <p role="status">You’re subscribed to Hatch updates.</p>

  return (
    <form className="subscribe" onSubmit={subscribe}>
      <label htmlFor="release-email">Get release updates</label>
      <div className="subscribe-fields">
        <input id="release-email" name="email" type="email" autoComplete="email" placeholder="you@example.com" required />
        <button type="submit" disabled={state === 'loading'}>{state === 'loading' ? 'Subscribing…' : 'Subscribe'}</button>
      </div>
      {state === 'invalid' && <p role="alert">Enter a valid email address.</p>}
      {state === 'error' && <p role="alert">Couldn’t subscribe. Please try again.</p>}
    </form>
  )
}
