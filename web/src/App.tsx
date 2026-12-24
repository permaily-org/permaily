import { useEffect } from 'react'
import { Navigate, Route, Routes, useLocation, useParams } from 'react-router'
import { AppShell } from './components/AppShell.tsx'
import { GuestOnly, RequireSession } from './components/SessionGate.tsx'
import { authorizeRoute, keepAuthorizationOn } from './lib/oauth.ts'
import { AccountsPage } from './pages/accounts/AccountsPage.tsx'
import { ConnectMailboxPage } from './pages/accounts/ConnectMailboxPage.tsx'
import { ForwardingSetupPage } from './pages/accounts/ForwardingSetupPage.tsx'
import { MailboxLayout } from './pages/accounts/MailboxLayout.tsx'
import { ActivityPage } from './pages/activity/ActivityPage.tsx'
import { AccountPage as AdminAccountPage } from './pages/admin/AccountPage.tsx'
import { AccountsPage as AdminAccountsPage } from './pages/admin/AccountsPage.tsx'
import { AdminGate } from './pages/admin/AdminLayout.tsx'
import { AdminsPage } from './pages/admin/AdminsPage.tsx'
import { InvitationsPage } from './pages/admin/InvitationsPage.tsx'
import { LogPage } from './pages/admin/LogPage.tsx'
import { ProvidersPage } from './pages/admin/ProvidersPage.tsx'
import { SignInPage } from './pages/auth/SignInPage.tsx'
import { ConnectionDetailPage } from './pages/connections/ConnectionDetailPage.tsx'
import { ConnectionsLayout, connectionsRoutes } from './pages/connections/ConnectionsLayout.tsx'
import { ConnectionsPage } from './pages/connections/ConnectionsPage.tsx'
import { ConsentPage } from './pages/consent/ConsentPage.tsx'
import { InboxIndexPage } from './pages/inbox/InboxIndexPage.tsx'
import { InboxPage } from './pages/inbox/InboxPage.tsx'
import { LinkPage } from './pages/inbox/Link.tsx'
import { MessagePage } from './pages/inbox/MessagePage.tsx'
import { MailboxPage } from './pages/mailboxes/MailboxPage.tsx'
import { OverviewPage } from './pages/overview/OverviewPage.tsx'
import { RuleEditorPage } from './pages/rules/RuleEditorPage.tsx'
import { RulesPage } from './pages/rules/RulesPage.tsx'
import { SettingsPage } from './pages/settings/SettingsPage.tsx'

export function App() {
  // A vendor's request is held only while the app shows its screen or signs in on the way to it (src/lib/oauth.ts).
  const { pathname } = useLocation()
  useEffect(() => keepAuthorizationOn(pathname), [pathname])
  return (
    <Routes>
      {/* Signing in and signing up: the only screens without a session */}
      <Route element={<GuestOnly />}>
        <Route path="sign-in" element={<SignInPage key="sign-in" mode="sign-in" />} />
        <Route path="sign-up" element={<SignInPage key="sign-up" mode="sign-up" />} />
      </Route>

      <Route element={<RequireSession />}>
        {/*
          Mailboxes and the inbox: in the app's shell, or, for an account that is closing or has not agreed to
          the terms, in a limited one that offers only what the server allows it (ADR 0026).
        */}
        <Route element={<MailboxLayout />}>
          <Route path="inbox" element={<InboxIndexPage />} />
          <Route path="inbox/:mailboxId" element={<InboxPage />} />
          <Route path="inbox/:mailboxId/:messageId" element={<MessagePage />} />
          <Route path="inbox/:mailboxId/:messageId/links/:link" element={<LinkPage />} />
          <Route path="accounts" element={<AccountsPage />} />
          {/* A mailbox read from a provider (ADR 0042): where connecting one lands, through /mailboxes/<id>. */}
          <Route path="accounts/:mailboxId" element={<MailboxPage />} />
          {/* The record of what left, with its downloads: reachable in the limited shell too (ADR 0041, choice 5). */}
          <Route path="activity" element={<ActivityPage />} />
        </Route>
        <Route element={<MailboxLayout flow />}>
          <Route path="accounts/:mailboxId/forwarding" element={<ForwardingSetupPage />} />
        </Route>

        {/*
          Connections: in the app's shell, or, for an account that has not agreed to the terms, in a limited one
          that lists, shows and revokes them, and never renews (ADR 0030, finding 17). The session gate decides which
          with these same paths and the router's own matching (`isConnectionsPath`). A vendor's overview does not end
          in its domain, which the app's server would take for a file (internal/webui).
        */}
        <Route element={<ConnectionsLayout />}>
          <Route path={connectionsRoutes.list} element={<ConnectionsPage />} />
          <Route path={connectionsRoutes.overview} element={<ConnectionDetailPage />} />
          <Route path={connectionsRoutes.connection} element={<ConnectionDetailPage />} />
        </Route>

        <Route element={<AppShell />}>
          <Route index element={<OverviewPage />} />
          <Route path="rules" element={<RulesPage />} />
          <Route path="rules/:id" element={<RuleEditorPage />} />
          <Route path="settings" element={<SettingsPage />} />

          {/* The admin panel: anyone who is not an admin is led where any unknown route leads */}
          <Route path="admin" element={<AdminGate />}>
            <Route index element={<Navigate to="accounts" replace />} />
            <Route path="accounts" element={<AdminAccountsPage />} />
            <Route path="accounts/:id" element={<AdminAccountPage />} />
            <Route path="invitations" element={<InvitationsPage />} />
            <Route path="providers" element={<ProvidersPage />} />
            <Route path="admins" element={<AdminsPage />} />
            <Route path="activity" element={<LogPage />} />
            <Route path="*" element={<Navigate to="/" replace />} />
          </Route>
        </Route>

        {/* Full-page flows without the sidebar */}
        <Route path="accounts/new" element={<ConnectMailboxPage />} />
        <Route path="accounts/new/forwarding" element={<Navigate to="/accounts/new" replace />} />

        {/*
          Where the server sends the browser back after connecting a mailbox to a provider (ADR 0042, "The trip"): the
          mailbox's page, or the list, which says why it wasn't connected (the fragment was read by src/lib/arrival.ts).
        */}
        <Route path="mailboxes" element={<Navigate to="/accounts" replace />} />
        <Route path="mailboxes/:mailboxId" element={<ToMailbox />} />

        {/*
          The consent screen a vendor sends the browser to (ADR 0030): the request was taken out of the address
          before the router ran (src/lib/oauth.ts), so signing in first comes back to it.
        */}
        <Route path={authorizeRoute} element={<ConsentPage />} />

        <Route path="*" element={<Navigate to="/" replace />} />
      </Route>
    </Routes>
  )
}

/** `/mailboxes/<id>`, where a trip to a provider lands, is the mailbox's page. */
function ToMailbox() {
  const { mailboxId = '' } = useParams()
  return <Navigate to={`/accounts/${encodeURIComponent(mailboxId)}`} replace />
}
