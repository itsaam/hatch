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
        <p><i /> pr-42.preview.example.com</p>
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

export default function PreviewDemo() {
  const [selected, setSelected] = useState(0)
  const track = useRef(null)
  const stage = useRef(null)

  useEffect(() => {
    const media = matchMedia('(min-width: 850px) and (min-height: 760px) and (prefers-reduced-motion: no-preference)')
    let frame
    let lastStep = 0

    function onScroll() {
      if (!media.matches || frame) return
      frame = requestAnimationFrame(() => {
        frame = undefined
        const travel = track.current.offsetHeight - stage.current.offsetHeight
        const stickyTop = parseFloat(getComputedStyle(stage.current).top)
        if (travel <= 0 || !Number.isFinite(stickyTop)) return
        const progress = Math.max(0, Math.min(1, (stickyTop - track.current.getBoundingClientRect().top) / travel))
        const next = Math.round(progress * (steps.length - 1))
        if (lastStep !== next) {
          lastStep = next
          setSelected(next)
        }
      })
    }

    onScroll()
    window.addEventListener('scroll', onScroll, { passive: true })
    window.addEventListener('resize', onScroll)
    return () => {
      window.removeEventListener('scroll', onScroll)
      window.removeEventListener('resize', onScroll)
      if (frame) cancelAnimationFrame(frame)
    }
  }, [])

  const step = steps[selected]
  const Scene = scenes[selected]

  return (
    <section className="workflow frame" id="workflow" aria-labelledby="workflow-title">
      <div className="workflow-intro">
        <h2 id="workflow-title">Why preview with Hatch?</h2>
        <p>Review a change on a running app with the database and services it actually uses. Give each pull request a temporary place to run on your own infrastructure.</p>
      </div>
      <div className="workflow-track" ref={track}>
        <div className={'workflow-stack ' + step.tone} ref={stage}>
          <div className="workflow-panels">
            <div className="step-controls" role="group" aria-label="Preview lifecycle">
              {steps.map(({ label }, index) => (
                <button key={label} type="button" className={steps[index].tone} aria-pressed={index === selected} onClick={() => setSelected(index)}>
                  {label}
                </button>
              ))}
              <span>Interactive example</span>
            </div>
            <div className="scene-copy">
              <h3>{step.heading}</h3>
              <p>{step.description}</p>
            </div>
            <div className="scene-demo" key={selected}>
              <Scene />
            </div>
          </div>
        </div>
      </div>
    </section>
  )
}
