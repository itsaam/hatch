import { useEffect, useRef } from 'react'

const tags = [
  ['GitHub PR', 'pink', 'github-app'],
  ['PostgreSQL', 'green', 'ex-node'],
  ['@hatchpr preview', 'peach', 'previews'],
  ['web:3000', 'blue', 'config'],
  ['.hatch.yml', 'amber', 'config'],
  ['BuildKit', 'navy', 'buildkit'],
  ['Dockerfile', 'jade', 'pourquoi'],
  ['Kubernetes', 'rust', 'installation'],
  ['Redis', 'blue', 'ex-python'],
  ['preview URL', 'pink', 'preview-url-not-opening'],
  ['Sidekiq', 'navy', 'ex-rails'],
]

const pointerRadius = 400
const pointerStrength = 14

export default function HeroTags() {
  const layer = useRef(null)

  useEffect(() => {
    const chips = Array.from(layer.current.querySelectorAll('.floating-tag'), root => ({
      root,
      link: root.querySelector('a'),
    }))
    const motion = matchMedia('(hover: hover) and (pointer: fine) and (prefers-reduced-motion: no-preference)')
    let frame = 0

    function reset() {
      cancelAnimationFrame(frame)
      frame = 0
      for (const { link } of chips) {
        link.style.removeProperty('--magnet-x')
        link.style.removeProperty('--magnet-y')
      }
    }

    function move(event) {
      if (!motion.matches || event.pointerType === 'touch') return
      cancelAnimationFrame(frame)
      const { clientX, clientY } = event
      frame = requestAnimationFrame(() => {
        frame = 0
        const offsets = chips.map(({ root }) => {
          const box = root.getBoundingClientRect()
          const x = clientX - (box.left + box.width / 2)
          const y = clientY - (box.top + box.height / 2)
          const distance = Math.hypot(x, y)
          const attraction = distance > 0 && distance < pointerRadius
            ? (1 - distance / pointerRadius) * pointerStrength / distance
            : 0
          return [x * attraction, y * attraction]
        })
        chips.forEach(({ link }, index) => {
          const [x, y] = offsets[index]
          link.style.setProperty('--magnet-x', x + 'px')
          link.style.setProperty('--magnet-y', y + 'px')
        })
      })
    }

    window.addEventListener('pointermove', move, { passive: true })
    document.documentElement.addEventListener('pointerleave', reset)
    window.addEventListener('blur', reset)
    motion.addEventListener('change', reset)
    return () => {
      window.removeEventListener('pointermove', move)
      document.documentElement.removeEventListener('pointerleave', reset)
      window.removeEventListener('blur', reset)
      motion.removeEventListener('change', reset)
      reset()
    }
  }, [])

  return (
    <div className="floating-tags" ref={layer}>
      {tags.map(([label, color, section], index) => (
        <span
          className={'floating-tag tag-' + (index + 1) + ' ' + color}
          key={label}
          style={{
            '--tag-index': index,
            '--float-period': (4.6 + (index % 5) * .27) + 's',
            '--float-offset': -index * .63 + 's',
          }}
        >
          <span className="floating-drift">
            <a href={'/docs/#' + section} target="_blank" rel="noopener noreferrer">
              <span className="floating-sizer" aria-hidden="true">{label}</span>
              <span className="floating-face">
                <span className="floating-text-window"><span className="floating-label">{label}</span></span>
                <span className="floating-square" aria-hidden="true" />
              </span>
              <span className="sr-only"> (opens in a new tab)</span>
            </a>
          </span>
        </span>
      ))}
    </div>
  )
}
