const toc = document.querySelector('.doc-toc')
const mobile = matchMedia('(max-width: 800px)')
const adaptToc = () => { toc.open = !mobile.matches }
adaptToc()
mobile.addEventListener('change', adaptToc)

function markCurrentSection() {
  for (const link of toc.querySelectorAll('a')) {
    if (link.hash === location.hash) link.setAttribute('aria-current', 'location')
    else link.removeAttribute('aria-current')
  }
}
addEventListener('hashchange', markCurrentSection)
markCurrentSection()
toc.addEventListener('click', event => {
  if (mobile.matches && event.target.closest('a')) toc.open = false
})

if (navigator.clipboard) {
  for (const code of document.querySelectorAll('pre > code[data-language]')) {
    const pre = code.parentElement
    const example = document.createElement('div')
    example.className = 'code-example'
    const toolbar = document.createElement('div')
    toolbar.className = 'code-toolbar'
    const language = document.createElement('span')
    language.textContent = code.dataset.language
    const button = document.createElement('button')
    button.type = 'button'
    button.textContent = 'Copy'
    button.setAttribute('aria-label', 'Copy ' + code.dataset.language + ' example')
    const feedback = document.createElement('span')
    feedback.className = 'sr-only'
    feedback.setAttribute('role', 'status')

    let reset
    button.addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText(code.textContent)
        button.textContent = 'Copied'
        feedback.textContent = 'Example copied'
      } catch {
        button.textContent = 'Try again'
        feedback.textContent = 'Could not copy the example'
      }
      clearTimeout(reset)
      reset = setTimeout(() => {
        button.textContent = 'Copy'
        feedback.textContent = ''
      }, 1600)
    })

    toolbar.append(language, button)
    pre.before(example)
    example.append(toolbar, feedback, pre)
  }
}

const query = new URLSearchParams(location.search).get('q')?.trim()
if (query) {
  const results = document.querySelector('.doc-results')
  const input = document.getElementById('doc-query')
  input.value = query
  results.hidden = false
  const terms = query.toLowerCase().split(/\s+/)
  let matches = 0
  const tocLabels = new Map(Array.from(toc.querySelectorAll('a'), link => [link.hash.slice(1), link.textContent]))
  for (const heading of document.querySelectorAll('.docs-layout article :is(h1, h2, h3)[id]')) {
    const label = tocLabels.get(heading.id) || heading.textContent
    let section = label + ' ' + heading.textContent
    for (let block = heading.nextElementSibling; block && !block.matches('h2, h3'); block = block.nextElementSibling) {
      section += ' ' + block.textContent
    }
    if (!terms.every(term => section.toLowerCase().includes(term))) continue
    const item = document.createElement('li')
    const result = document.createElement('a')
    result.href = '#' + heading.id
    result.textContent = label
    item.append(result)
    results.querySelector('ul').append(item)
    matches += 1
  }
  results.querySelector('p').textContent = matches === 0
    ? 'No matching sections.'
    : matches + (matches === 1 ? ' matching section' : ' matching sections')
}
