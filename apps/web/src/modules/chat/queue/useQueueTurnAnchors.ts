import { useEffect, useEffectEvent, useRef } from 'react'
import {
  isRuntimeContinuationUserTurn,
  isRuntimeSteerUserTurn,
  type ChatMessage,
} from '@memohai/core/chat-engine'

function findPrecedingUserAnchorId(messages: readonly ChatMessage[], turnIndex: number): string {
  for (let cursor = turnIndex - 1; cursor >= 0; cursor -= 1) {
    const previous = messages[cursor]
    if (previous?.role !== 'user') continue
    const anchorId = previous.id.trim()
    if (anchorId) return anchorId
  }
  return ''
}

export function useQueueTurnAnchors(
  messages: readonly ChatMessage[],
  pinAfterSteer: (anchorId: string) => void,
  pinAfterFollowUp: (anchorId: string) => void,
  resetKey = '',
): void {
  const seenSteerIdsRef = useRef<Set<string> | null>(null)
  const seenContinuationIdsRef = useRef<Set<string> | null>(null)
  const lastResetKeyRef = useRef(resetKey)

  const handlePinSteer = useEffectEvent((anchorId: string) => {
    pinAfterSteer(anchorId)
  })
  const handlePinFollowUp = useEffectEvent((anchorId: string) => {
    pinAfterFollowUp(anchorId)
  })

  useEffect(() => {
    if (lastResetKeyRef.current !== resetKey) {
      lastResetKeyRef.current = resetKey
      seenSteerIdsRef.current = null
      seenContinuationIdsRef.current = null
    }

    const steerTurns = messages.filter(isRuntimeSteerUserTurn)
    const continuationTurns = messages.filter(isRuntimeContinuationUserTurn)

    if (seenSteerIdsRef.current === null) {
      seenSteerIdsRef.current = new Set(steerTurns.map((m) => m.id))
      seenContinuationIdsRef.current = new Set(continuationTurns.map((m) => m.id))
      return
    }

    const seenSteers = seenSteerIdsRef.current
    const freshSteers = steerTurns.filter((m) => !seenSteers.has(m.id))
    for (const turn of steerTurns) seenSteers.add(turn.id)
    const latestSteer = freshSteers[freshSteers.length - 1]
    if (latestSteer) {
      const anchorId = findPrecedingUserAnchorId(messages, messages.indexOf(latestSteer))
      if (anchorId) handlePinSteer(anchorId)
    }

    const seenContinuations = seenContinuationIdsRef.current!
    const freshContinuations = continuationTurns.filter((m) => !seenContinuations.has(m.id))
    for (const turn of continuationTurns) seenContinuations.add(turn.id)
    const latestContinuation = freshContinuations[freshContinuations.length - 1]
    if (latestContinuation) {
      const anchorId = findPrecedingUserAnchorId(messages, messages.indexOf(latestContinuation))
      if (anchorId) handlePinFollowUp(anchorId)
    }
  }, [messages, resetKey])
}
