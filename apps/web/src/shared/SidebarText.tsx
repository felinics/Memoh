const hanWeights = {
  session: 'font-[355]',
  bot: 'font-[405]',
  preview: 'font-[360]',
}

interface SidebarTextProps {
  readonly variant: keyof typeof hanWeights
  readonly children: string
}

// MiSans and Inter need different weights even within the same title, regardless of UI language.
export function SidebarText({ variant, children }: SidebarTextProps) {
  const runs = children.split(/([\p{Script=Han}\u3000-\u303f\uff01-\uff60]+)/u)
  if (runs.length === 1) return children

  return runs.map((text, index) => index % 2 === 0 ? text : (
    <span key={index} className={`${hanWeights[variant]} dark:[font-weight:inherit]`}>
      {text}
    </span>
  ))
}
