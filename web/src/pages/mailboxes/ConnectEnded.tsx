import { useEffect, useState } from 'react'
import { Notice } from '../../components/ui/index.ts'
import type { ConnectReason } from '../../lib/api.ts'
import { dropConnectArrival, useConnectArrival } from '../../lib/arrival.ts'
import { useMailboxProviders } from './shared.tsx'
import { connectEnded, outlookOffered } from './words.ts'

/**
 * Why a trip to connect a mailbox came back without one (`/mailboxes#connect_error=<reason>`, taken out of the address
 * by `src/lib/arrival.ts`), said once on the list of mailboxes in fixed words. It lives in memory only and is
 * forgotten once said: a reload says nothing. `provider_failed` says that an organisation's administrator may
 * need to approve Permaily only while Outlook is offered, which it asks the server.
 */
export function ConnectEnded() {
  const arrived = useConnectArrival()
  const [reason, setReason] = useState<ConnectReason | null>(null)
  // Said once: taken into the page's memory and out of the arrival's, so a later visit says nothing.
  useEffect(() => {
    if (!arrived) return
    setReason(arrived)
    dropConnectArrival()
  }, [arrived])
  const providers = useMailboxProviders(reason === 'provider_failed')
  if (!reason) return null
  const { title, text } = connectEnded(reason, outlookOffered(providers))
  return (
    <div className="mt-4 max-w-3xl">
      <Notice title={title}>{text}</Notice>
    </div>
  )
}
