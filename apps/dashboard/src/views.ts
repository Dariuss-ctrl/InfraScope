// The investigation views: the navigation tabs, and the routes behind them.
export const views = [
  { path: 'services', title: 'Services' },
  { path: 'traces', title: 'Traces' },
  { path: 'logs', title: 'Logs' },
  { path: 'deployments', title: 'Deployments' },
  { path: 'alerts', title: 'Alerts' },
] as const

export type ViewPath = (typeof views)[number]['path']
