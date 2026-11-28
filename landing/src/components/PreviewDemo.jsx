import { useEffect, useRef, useState } from 'react'

const steps = [
  { label: 'Request', tone: 'request', heading: 'A comment starts the build.', description: 'Request a preview when the pull request is ready to review.' },
  { label: 'Review', tone: 'review', heading: 'Review a working app.', description: 'Hatch posts a URL to the preview on the pull request. Open it to test the change with its dependencies.' },
  { label: 'Close', tone: 'close', heading: 'Close the PR to clean up.', description: 'Hatch removes the preview and its temporary data when you close or merge the pull request.' },
]

function RequestScene() {
  return (
    <div className="chat">
      <p>Can I try the new checkout?</p>
      <p><code>@hatchpr preview</code></p>
      <p>Building the app for PR #42.</p>
      <p>Preview ready <span>↗</span></p>
    </div>
  )
}

function ReviewScene() {
  return (
    <div className="review-demo">
      <div className="example-window">
        <p><i /> pr-42.hatchpr.dev</p>
        <div><strong>Checkout</strong><span>Cart and payments are ready to test.</span></div>
      </div>
      <div className="example-window">
        <p><i /> GitHub · acme/storefront #42</p>
        <div><strong>Preview ready</strong><span>Posted by hatchpr</span></div>
      </div>
    </div>
  )
}

function CloseScene() {
  return (
    <ol className="cleanup-demo">
      <li><span>✓</span> Pull request closed</li>
      <li><span>✓</span> Preview resources removed</li>
      <li><span>✓</span> Capacity is available for another PR</li>
    </ol>
  )
}

const scenes = [RequestScene, ReviewScene, CloseScene]

const lastStep = steps.length - 1
const exitHold = .45

function scrollGeometry(track, stage) {
  const style = getComputedStyle(stage)
  if (style.position !== 'sticky') return null

  const top = track.getBoundingClientRect().top
  const pinnedTop = parseFloat(style.top)
  const distance = track.offsetHeight - stage.offsetHeight
  if (!Number.isFinite(pinnedTop) || distance <= 0) return null

  return { top, pinnedTop, stepLength: distance / (lastStep + exitHold) }
}

function panelPosition(raw) {
  const position = Math.max(0, Math.min(lastStep, raw))
  const whole = Math.floor(position)
  const slide = Math.max(0, Math.min(1, (position - whole - .22) / .72))
  return whole + slide
}

export default function PreviewDemo() {
  const [selected, setSelected] = useState(0)
  const track = useRef(null)
  const stage = useRef(null)
  const controls = useRef(null)
  const visibleStep = useRef(0)

  useEffect(() => {
    let frame
    const motionPreference = matchMedia('(prefers-reduced-motion: reduce)')

    function update() {
      frame = undefined
      const geometry = scrollGeometry(track.current, stage.current)
      if (!geometry) return

      const progress = panelPosition((geometry.pinnedTop - geometry.top) / geometry.stepLength)
      stage.current.style.setProperty('--panel-progress', progress)
      const next = Math.round(progress)
      if (visibleStep.current !== next) {
        visibleStep.current = next
        setSelected(next)
      }
    }

    function onScroll() {
      if (frame === undefined) frame = requestAnimationFrame(update)
    }

    function refreshMode() {
      const panel = stage.current
      panel.style.setProperty('--step-controls-height', controls.current.offsetHeight + 'px')
      const headerClearance = parseFloat(getComputedStyle(panel).getPropertyValue('--workflow-header-clearance'))
      const available = window.innerHeight - headerClearance - panel.offsetHeight
      const fits = Number.isFinite(headerClearance) && available >= 32
      if (fits) panel.style.setProperty('--workflow-pin-top', Math.round(headerClearance + available / 2) + 'px')
      track.current.dataset.pinned = String(fits)
      onScroll()
    }

    const resize = new ResizeObserver(refreshMode)
    resize.observe(stage.current)
    resize.observe(controls.current)
    refreshMode()
    window.addEventListener('scroll', onScroll, { passive: true })
    window.addEventListener('resize', refreshMode)
    motionPreference.addEventListener('change', refreshMode)
    return () => {
      resize.disconnect()
      window.removeEventListener('scroll', onScroll)
      window.removeEventListener('resize', refreshMode)
      motionPreference.removeEventListener('change', refreshMode)
      if (frame !== undefined) cancelAnimationFrame(frame)
    }
  }, [])

  function selectStep(index) {
    const geometry = scrollGeometry(track.current, stage.current)
    if (!geometry) {
      visibleStep.current = index
      setSelected(index)
      return
    }
    const { top, pinnedTop, stepLength } = geometry
    window.scrollTo({
      top: window.scrollY + top - pinnedTop + index * stepLength,
      behavior: 'smooth',
    })
  }

  return (
    <section className="workflow frame" id="workflow" aria-labelledby="workflow-title">
      <div className="workflow-intro">
        <h2 id="workflow-title">Why preview with Hatch?</h2>
        <p>Review a change on a running app with the database and services it actually uses. Give each pull request a temporary place to run on your own infrastructure.</p>
      </div>
      <div className="workflow-track" ref={track}>
        <div className={'workflow-stack ' + steps[selected].tone} ref={stage}>
          <div className="step-controls" ref={controls} role="group" aria-label="Preview lifecycle">
            {steps.map(({ label }, index) => (
              <button key={label} type="button" aria-pressed={index === selected} onClick={() => selectStep(index)}>
                {label}
              </button>
            ))}
            <span>Interactive example</span>
          </div>
          <div className="workflow-deck" data-reveal>
            {steps.map(({ label, tone, heading, description }, index) => {
              const Scene = scenes[index]
              return (
                <div key={label} className={'workflow-panels ' + tone} style={{ '--panel-index': index }} aria-hidden={index !== selected}>
                  <div className="scene-copy">
                    <h3>{heading}</h3>
                    <p>{description}</p>
                  </div>
                  <div className="scene-demo"><Scene /></div>
                </div>
              )
            })}
          </div>
        </div>
      </div>
    </section>
  )
}
