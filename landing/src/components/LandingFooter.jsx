import EmailCapture from './EmailCapture.jsx'

export default function LandingFooter({ source }) {
  return (
    <footer className="landing-footer" id="footer">
      <div className="footer-main">
        <div className="footer-intro">
          <a className="wordmark" href="/" aria-label="Hatch home">Hatch</a>
          <p>Open-source, self-hosted previews for GitHub pull requests.</p>
          <EmailCapture />
        </div>
        <nav className="footer-nav" aria-label="Footer navigation">
          <div>
            <h2>Get started</h2>
            <ul>
              <li><a href="/docs/#quickstart">Quickstart</a></li>
              <li><a href="/docs/#installation">Self-host Hatch</a></li>
              <li><a href="/docs/#cli">CLI</a></li>
            </ul>
          </div>
          <div>
            <h2>Resources</h2>
            <ul>
              <li><a href="/docs/">Documentation</a></li>
              <li><a href="/#examples">Examples</a></li>
              <li><a href="/app/">Dashboard</a></li>
            </ul>
          </div>
          <div>
            <h2>Project</h2>
            <ul>
              <li><a href={source}>GitHub</a></li>
              <li><a href={source + '/releases'}>Releases</a></li>
              <li><a href={source + '/issues'}>Report an issue</a></li>
              <li><a href={source + '/blob/main/LICENSE'}>AGPL-3.0 license</a></li>
            </ul>
          </div>
        </nav>
      </div>
      <div className="footer-engraving" aria-hidden="true">
        <img src="/footer-architecture.png" width="2000" height="720" alt="" loading="lazy" decoding="async" />
      </div>
    </footer>
  )
}
