import markup from '../../../examples/pulse/index.html?raw'
import sunset from '../../../examples/pulse/sunset.svg?raw'
import css from '../../../examples/pulse/style.css?raw'
import script from '../../../examples/pulse/app.js?raw'

// The source example can be opened directly. Inline the local illustration
// for the three-file download and the network-free preview.
const style = css.replace('./sunset.svg', () => `data:image/svg+xml,${encodeURIComponent(sunset)}`)

// Only the reviewed sample shipped with this build can execute here. Never
// accept a user's project files, template text or translations as markup.
// User-authored pages use staticPreview and the script-free HtmlPreview.
const translations = [
  ['zh-CN', 'en', 'ja'],
  ['专注时钟', 'Focus timer', '集中タイマー'],
  ['准备专注', 'Ready', '準備完了'],
  ['已完成', 'Complete', '完了'],
  ['专注中', 'Focusing', '集中中'],
  ['已暂停', 'Paused', '一時停止中'],
  ['再来一次', 'Restart', 'もう一度'],
  ['开始', 'Start', '開始'],
  ['暂停', 'Pause', '一時停止'],
  ['继续', 'Resume', '再開'],
  ['重置', 'Reset', 'リセット'],
] as const
const policy = '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; img-src data:; script-src \'unsafe-inline\'; style-src \'unsafe-inline\'; form-action \'none\'; base-uri \'none\'">'

export function pulseExample(locale: string) {
  const column = locale.startsWith('zh') ? 0 : locale.startsWith('ja') ? 2 : 1
  const translate = (value: string) => translations.reduce((result, words) => result.replaceAll(words[0], words[column]), value)
  const page = translate(markup)
  const logic = translate(script)
  const document = page.replace('<head>', '<head>' + policy)
    .replace('<link rel="stylesheet" href="style.css" />', () => `<style>${style}</style>`)
    .replace('<script src="app.js" defer></script>', () => `<script>${logic}</script>`)
  return {
    document,
    files: [
      { filename: 'index.html', label: 'HTML', content: page },
      { filename: 'style.css', label: 'CSS', content: style },
      { filename: 'app.js', label: 'JS', content: logic },
    ],
  }
}
