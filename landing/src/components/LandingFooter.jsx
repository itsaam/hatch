import EmailCapture from './EmailCapture.jsx'

export default function LandingFooter({ source }) {
  return (
    <footer className="landing-footer">
      <div className="frame">
        <div className="footer-main">
          <div className="footer-intro">
            <a className="wordmark" href="/" aria-label="Hatch home">Hatch</a>
            <p>Open-source previews for GitHub pull requests.</p>
            <nav className="footer-nav" aria-label="Footer navigation">
              <div>
                <h2>Get started</h2>
                <ul>
                  <li><a href="/docs/#quickstart">Quickstart</a></li>
                  <li><a href="/docs/#installation">Self-host Hatch</a></li>
                  <li><a href="/docs/">Documentation</a></li>
                  <li><a href="/app/">Dashboard</a></li>
                </ul>
              </div>
              <div>
                <h2>Project</h2>
                <ul>
                  <li><a href={source}>GitHub</a></li>
                  <li><a href={source + '/releases'}>Releases</a></li>
                  <li><a href={source + '/issues'}>Report an issue</a></li>
                </ul>
              </div>
            </nav>
          </div>
          <div className="footer-illustration" aria-hidden="true" data-reveal>
            <div className="footer-track"><i /></div>
            <span className="footer-marker marker-request"><i /> Pull request</span>
            <span className="footer-marker marker-build"><i /> Build</span>
            <span className="footer-marker marker-preview"><i /> Preview ready</span>
          </div>
        </div>
        <div className="footer-bottom">
          <EmailCapture />
          <a href={source + '/blob/main/LICENSE'}>AGPL-3.0 license <span aria-hidden="true">↗</span></a>
        </div>
      </div>
    </footer>
  )
}
