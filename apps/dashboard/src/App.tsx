import type { ReactElement } from 'react'
import { Navigate, Route, Routes } from 'react-router'
import { Layout } from './components/Layout.tsx'
import { RequireSession } from './components/RequireSession.tsx'
import { EditAlertRulePage, NewAlertRulePage } from './pages/AlertRulePage.tsx'
import { AlertsPage } from './pages/AlertsPage.tsx'
import { DeploymentPage } from './pages/DeploymentPage.tsx'
import { DeploymentsPage } from './pages/DeploymentsPage.tsx'
import { LoginPage } from './pages/LoginPage.tsx'
import { LogsPage } from './pages/LogsPage.tsx'
import { NotFoundPage } from './pages/NotFoundPage.tsx'
import { ServicesPage } from './pages/ServicesPage.tsx'
import { StatusPage } from './pages/StatusPage.tsx'
import { TracePage } from './pages/TracePage.tsx'
import { TracesPage } from './pages/TracesPage.tsx'
import { type ViewPath, views } from './views.ts'

// The page behind each navigation tab.
const pages: Record<ViewPath, ReactElement> = {
  services: <ServicesPage />,
  traces: <TracesPage />,
  logs: <LogsPage />,
  deployments: <DeploymentsPage />,
  alerts: <AlertsPage />,
}

// Routes are separate from the router so tests can mount them in memory.
export function AppRoutes() {
  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      <Route element={<RequireSession />}>
        <Route element={<Layout />}>
          <Route index element={<Navigate to="/services" replace />} />
          {views.map((view) => (
            <Route
              key={view.path}
              path={view.path}
              element={pages[view.path]}
            />
          ))}
          <Route path="traces/:traceId" element={<TracePage />} />
          <Route path="deployments/:deploymentId" element={<DeploymentPage />} />
          <Route path="alerts/rules/new" element={<NewAlertRulePage />} />
          <Route path="alerts/rules/:ruleId" element={<EditAlertRulePage />} />
          <Route path="status" element={<StatusPage />} />
          <Route path="*" element={<NotFoundPage />} />
        </Route>
      </Route>
    </Routes>
  )
}
