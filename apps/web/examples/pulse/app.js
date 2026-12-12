'use strict'

/** @param {string} id */
function element(id) {
  const node = document.getElementById(id)
  if (!node) throw new Error('Missing element #' + id)
  return node
}

const dial = element('dial')
const time = element('time')
const statusLine = element('status')
const toggle = element('toggle')
const reset = element('reset')
const total = 25 * 60 * 1000
let remaining = total
/** @type {number | null} */
let deadline = null
/** @type {number | undefined} */
let timer

time.setAttribute('role', 'timer')
statusLine.setAttribute('role', 'status')
function render() {
  const seconds = Math.ceil(remaining / 1000)
  time.textContent = [Math.floor(seconds / 60), seconds % 60].map(value => String(value).padStart(2, '0')).join(':')
  document.title = time.textContent + ' · Pulse'
  dial.style.setProperty('--progress', String(1 - remaining / total))
  const running = deadline !== null
  const status = remaining === 0 ? '已完成' : running ? '专注中' : remaining === total ? '准备专注' : '已暂停'
  const action = running ? '暂停' : remaining === 0 ? '再来一次' : remaining === total ? '开始' : '继续'
  if (statusLine.textContent !== status) statusLine.textContent = status
  if (toggle.textContent !== action) toggle.textContent = action
  toggle.dataset.running = String(running)
}

function update() {
  if (deadline === null) return
  remaining = Math.max(0, deadline - Date.now())
  if (remaining === 0) {
    clearInterval(timer)
    deadline = null
  }
  render()
}
toggle.addEventListener('click', () => {
  if (deadline !== null) {
    update()
    clearInterval(timer)
    deadline = null
  } else {
    if (!remaining) remaining = total
    deadline = Date.now() + remaining
    timer = setInterval(update, 200)
  }
  render()
})
reset.addEventListener('click', () => {
  clearInterval(timer)
  deadline = null
  remaining = total
  render()
})
document.addEventListener('visibilitychange', update)
render()
