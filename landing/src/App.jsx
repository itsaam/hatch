import { useEffect } from 'react'
import Logo from './components/Logo.jsx'
import EmailCapture from './components/EmailCapture.jsx'
import PreviewDemo from './components/PreviewDemo.jsx'

const source = 'https://github.com/itsaam/hatch'
const navigation = [
  { title: 'Docs', url: '/docs/' },
  { title: 'Templates', url: '#examples' },
  { title: 'Deploy', url: '#deploy' },
  { title: 'GitHub', url: source },
]
const tags = [
  ['GitHub PR', 'pink'], ['PostgreSQL', 'green'], ['@hatchpr preview', 'peach'],
  ['web:3000', 'blue'], ['.hatch.yml', 'amber'], ['BuildKit', 'navy'],
  ['Dockerfile', 'jade'], ['Kubernetes', 'rust'], ['Redis', 'blue'],
  ['preview URL', 'pink'], ['Sidekiq', 'navy'],
]
const projects = [
  { name: 'Next.js + Postgres', text: 'An app with its own database', className: 'jade', url: 'https://github.com/itsaam/template-nextjs-postgres' },
  { name: 'FastAPI + Postgres', text: 'An API with a temporary database', className: 'pink', url: 'https://github.com/itsaam/template-fastapi-postgres' },
  { name: 'Rails + Sidekiq', text: 'A Rails app and its worker', className: 'blue', url: 'https://github.com/itsaam/template-rails-sidekiq' },
]
const stack = ['Docker', 'PostgreSQL', 'Kubernetes', 'BuildKit', 'Redis', 'Next.js', 'Django', 'Sidekiq', 'FastAPI']
const sampleConfig = [
  'version: 1',
  'services:',
  '  web:',
  '    build: .',
  '    port: 3000',
  '    expose: true',
  '    env:',
  '      DATABASE_URL: postgres://app:${DB_PASSWORD}@db:5432/app',
  '    depends_on: [db]',
  '  db:',
  '    image: postgres:16-alpine',
  '    env:',
  '      POSTGRES_USER: app',
  '      POSTGRES_PASSWORD: ${DB_PASSWORD}',
  '      POSTGRES_DB: app',
].join('\n')

function Header() {
  return (
    <header className="landing-header">
      <a className="skip-link" href="#main">Skip to content</a>
      <nav className="nav-group nav-left" aria-label="Main navigation">
        <Logo />
        <div className="nav-links">
          {navigation.map(link => <a key={link.title} href={link.url}>{link.title}</a>)}
        </div>
      </nav>
      <div className="nav-group nav-right">
        <form className="docs-search" action="/docs/">
          <span className="magnifier" aria-hidden="true" />
          <label className="sr-only" htmlFor="docs-search">Find in docs</label>
          <input id="docs-search" name="q" type="search" placeholder="Find in docs" required />
        </form>
        <a className="open-dashboard" href="/app/">Dashboard</a>
        <details className="mobile-menu">
          <summary aria-label="Menu"><span aria-hidden="true" /></summary>
          <nav aria-label="Mobile navigation" onClick={event => {
            if (event.target.closest('a')) event.currentTarget.parentElement.open = false
          }}>
            {navigation.map(link => <a key={link.title} href={link.url}>{link.title}</a>)}
          </nav>
        </details>
      </div>
    </header>
  )
}

function Hero() {
  return (
    <section className="landing-hero" aria-labelledby="headline">
      <div className="floating-tags" aria-hidden="true">
        {tags.map(([label, color], index) => (
          <span className={'floating-tag tag-' + (index + 1) + ' ' + color} key={label}>{label}</span>
        ))}
      </div>
      <div className="hero-content">
        <a className="release-link" href={source + '/releases/tag/v0.2.1'}>
          <img src="/favicon.svg" alt="" width="34" height="34" /><span>Hatch CLI v0.2.1</span>
        </a>
        <h1 id="headline">Preview the <em>full stack</em><br />on a pull request</h1>
        <p>Hatch turns GitHub pull requests into shareable previews with their own app, database and services.</p>
        <div className="hero-actions">
          <a className="hero-button" href="/docs/#quickstart">Set up your first preview</a>
          <a className="hero-button secondary" href="#workflow">↓ How previews work</a>
        </div>
        <div className="built-for">
          <span>Built for</span>
          <ul aria-label="Supported technologies">
            <li>GitHub</li><li>Docker</li><li>BuildKit</li><li>Kubernetes</li>
          </ul>
        </div>
      </div>
    </section>
  )
}

function StackFeatures() {
  return (
    <section className="stack-section" id="deploy" aria-labelledby="stack-title">
      <div className="stack-orbit">
        <div className="orbit-words" data-reveal aria-hidden="true">
          {stack.map((name, index) => <span className={'orbit-word orbit-' + index} style={{ '--order': index }} key={name}>{name}</span>)}
        </div>
        <div className="orbit-copy">
          <h2 id="stack-title">Your stack, one preview</h2>
          <p>Run an app with its databases, caches and workers.</p>
          <a className="hero-button" href="/docs/#templates">Explore examples</a>
        </div>
      </div>
      <div className="feature-mosaic frame">
        <article className="mosaic-tall">
          <div className="mosaic-copy">
            <h3>Services start together.</h3>
            <p>Declare what your app needs. Hatch starts services in dependency order inside the preview.</p>
          </div>
          <div className="mosaic-art service-art" aria-hidden="true">
            <div className="service-list">
              <p><i /> Database <span>Ready</span></p>
              <p><i /> Cache <span>Ready</span></p>
              <p><i /> Worker <span>Ready</span></p>
              <p><i /> Web <span>Exposed</span></p>
            </div>
          </div>
        </article>
        <article className="mosaic-config">
          <div className="mosaic-art config-art">
            <pre tabIndex="0" aria-label="Example Hatch configuration"><code>{sampleConfig}</code></pre>
          </div>
          <div className="mosaic-copy">
            <h3>Describe the preview in YAML.</h3>
            <p>Use <code>.hatch.yml</code> to set service ports, health checks and runtime variables. <a href="/docs/#ex-node">See the Node and PostgreSQL example.</a></p>
          </div>
        </article>
        <article className="mosaic-host">
          <div className="mosaic-art host-art" aria-hidden="true">
            <div className="host-blocks"><span>Hatch</span><span>BuildKit</span><span>Preview</span></div>
          </div>
          <div className="mosaic-copy">
            <h3>Run it where you want.</h3>
            <p>Deploy on a Docker host with Traefik or run previews in Kubernetes namespaces with a dedicated builder.</p>
            <a href="/docs/#installation">Deployment docs ↗</a>
          </div>
        </article>
      </div>
    </section>
  )
}

export default function App() {
  useEffect(() => {
    if (matchMedia('(prefers-reduced-motion: reduce)').matches || !('IntersectionObserver' in window)) return
    const observer = new IntersectionObserver(entries => {
      for (const entry of entries) {
        if (!entry.isIntersecting) continue
        entry.target.classList.add('arrived')
        observer.unobserve(entry.target)
      }
    }, { threshold: .35 })
    document.querySelectorAll('[data-reveal]').forEach(element => observer.observe(element))
    return () => observer.disconnect()
  }, [])

  return (
    <div className="landing">
      <Header />
      <main id="main">
        <Hero />
        <PreviewDemo />
        <section className="project-examples frame" id="examples">
          <h2>Hatch previews in action</h2>
          <div className="project-grid">
            {projects.map(project => (
              <a href={project.url} key={project.name}>
                <span className={'project-tag ' + project.className}>{project.name}</span>
                <span>{project.text}</span>
              </a>
            ))}
          </div>
        </section>

        <section className="first-preview frame">
          <p className="statement" data-reveal>Give reviewers a working environment for the change they’re reviewing, with the services it needs.</p>
          <div className="start-box">
            <h2>Start with your repo</h2>
            <a className="command-link" href="/docs/#cli"><code>npx @hatchpr/cli init</code><span aria-hidden="true">↵</span></a>
          </div>
        </section>

        <StackFeatures />

        <section className="start-paths frame">
          <h2>Hatch is open source.<br /><span>Here’s where to start.</span></h2>
          <div className="path-track">
            <a href="/docs/#quickstart"><h3>Configure your first preview</h3><p>Set up the GitHub App and add a config to your repo.</p><span aria-hidden="true">↗</span></a>
            <a href="/docs/#installation"><h3>Deploy Hatch</h3><p>Use Docker Compose or Kubernetes and Argo CD.</p><span aria-hidden="true">↗</span></a>
            <a href={source}><h3>Explore the source</h3><p>Browse the code, open an issue or contribute.</p><span aria-hidden="true">↗</span></a>
          </div>
        </section>
      </main>
      <footer className="landing-footer frame">
        <div className="footer-community">
          <h2>Hatch is built in public.</h2>
          <p>Follow releases and changes to the CLI, preview runtime and GitHub App.</p>
          <EmailCapture />
        </div>
        <div className="footer-links">
          <Logo />
          <nav aria-label="Footer navigation">
            <a href="/docs/">Docs</a>
            <a href={source}>GitHub</a>
            <a href={source + '/releases'}>Releases</a>
          </nav>
        </div>
      </footer>
    </div>
  )
}
