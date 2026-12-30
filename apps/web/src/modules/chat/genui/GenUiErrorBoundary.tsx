import { Component, type ReactNode } from 'react'
import { ChatCodeBlock } from '@/shared/markdown'

export function GenUiFallback({ rawSource }: { rawSource: string }) {
  if (!rawSource.trim()) return null
  return (
    <div data-genui-fallback="true">
      <ChatCodeBlock code={rawSource} language="json" />
    </div>
  )
}

interface BoundaryProps {
  rawSource: string
  isStreaming: boolean
  children: ReactNode
}

export class GenUiErrorBoundary extends Component<BoundaryProps, { failed: boolean }> {
  override state = { failed: false }

  static getDerivedStateFromError() {
    return { failed: true }
  }

  override componentDidUpdate(previous: BoundaryProps) {
    // Retry a failing stream on replacement or completion, never once per token.
    const replaced = !this.props.rawSource.startsWith(previous.rawSource)
    const completed = previous.isStreaming && !this.props.isStreaming
    if (this.state.failed && (replaced || completed)) {
      this.setState({ failed: false })
    }
  }

  override render() {
    return this.state.failed ? <GenUiFallback rawSource={this.props.rawSource} /> : this.props.children
  }
}
