import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { Link } from 'react-router'
import { type Alert, describeCondition, formatAlertValue, listAlerts, listRules, overviewRange } from '../api/alerts.ts'
import { evaluatorStalled } from '../api/status.ts'
import { AlertStateBadge, RuleStateBadge } from '../components/AlertBadges.tsx'
import { ErrorState } from '../components/ErrorState.tsx'
import { AlertIcon } from '../components/Icons.tsx'
import { formatDateTime } from '../format.ts'
import { alertRulePath, newAlertRulePath, servicesPath } from '../links.ts'
import { useStatus } from '../platform.ts'

// Rules are evaluated every 30 s, so the page refreshes twice as often: a
// change shows up within one evaluation of happening.
const refresh = 15_000

// More active alerts than this would be one per rule in a large setup; the
// list says so rather than paging.
const activeLimit = 200

export function AlertsPage() {
  const rules = useQuery({
    queryKey: ['alert-rules'],
    queryFn: ({ signal }) => listRules(signal),
    refetchInterval: refresh,
  })
  const active = useQuery({
    queryKey: ['alerts', 'active'],
    queryFn: ({ signal }) => listAlerts('active', null, signal, activeLimit),
    refetchInterval: refresh,
  })
  const history = useInfiniteQuery({
    queryKey: ['alerts', 'all'],
    queryFn: ({ pageParam, signal }) => listAlerts('all', pageParam, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (last) => last.next_cursor,
    refetchInterval: refresh,
  })

  const changes = history.data?.pages.flatMap((page) => page.alerts) ?? []
  const noRules = rules.isSuccess && rules.data.length === 0
  return (
    <section className="page">
      <div className="page__header">
        <div className="page__title">
          <h1>Alerts</h1>
          <p className="page__subtitle">
            Threshold rules on each service's error rate, p95 latency and request rate.
          </p>
        </div>
        <Link className="button-link button-link--primary" to={newAlertRulePath}>
          New rule
        </Link>
      </div>

      <EvaluatorState />

      <div className="section-heading">
        <h2>Active</h2>
        <p className="page__subtitle">Rules whose condition holds now: pending until it has held long enough, then firing.</p>
      </div>
      {active.isPending && <p className="loading">Loading active alerts…</p>}
      {active.isError && <ErrorState error={active.error} />}
      {active.isSuccess && active.data.alerts.length === 0 && (
        noRules ? (
          <p className="empty">Nothing is watched yet. Create a rule to be told when a service crosses a threshold.</p>
        ) : (
          <p className="all-clear">No alert is firing or pending.</p>
        )
      )}
      {active.isSuccess && active.data.alerts.length > 0 && (
        <AlertTable label="Active alerts" alerts={active.data.alerts} time="Since" />
      )}
      {active.data?.next_cursor && (
        <p className="notice">
          <AlertIcon />
          <span>More than {activeLimit} alerts are active. The oldest are not shown.</span>
        </p>
      )}

      <div className="section-heading">
        <h2>Rules</h2>
      </div>
      {rules.isPending && <p className="loading">Loading rules…</p>}
      {rules.isError && <ErrorState error={rules.error} />}
      {noRules && (
        <p className="empty">
          No rules yet. <Link to={newAlertRulePath}>Create the first one</Link>.
        </p>
      )}
      {rules.isSuccess && rules.data.length > 0 && (
        <div className="table-wrap">
          <table className="results" aria-label="Alert rules">
            <thead>
              <tr>
                <th scope="col">Rule</th>
                <th scope="col">Condition</th>
                <th scope="col">State</th>
                <th scope="col" className="results__number">
                  Last evaluated
                </th>
              </tr>
            </thead>
            <tbody>
              {rules.data.map((rule) => (
                <tr key={rule.id} className={rule.enabled && rule.state === 'firing' ? 'results__row--bad' : undefined}>
                  <td>
                    <Link className="strong-link" to={alertRulePath(rule.id)}>
                      {rule.name}
                    </Link>
                    <div className="cell-note">{rule.service}</div>
                  </td>
                  <td>{describeCondition(rule)}</td>
                  <td>
                    <RuleStateBadge rule={rule} />
                    {rule.active_since && <div className="cell-note">since {formatDateTime(rule.active_since)}</div>}
                  </td>
                  <td className="results__number">
                    {rule.last_evaluated_at ? formatDateTime(rule.last_evaluated_at) : <span className="muted">not yet</span>}
                    {rule.last_error && (
                      <div className="cell-note">
                        <span className="badge badge--warn" title={rule.last_error}>
                          last evaluation failed
                        </span>
                      </div>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <div className="section-heading">
        <h2>History</h2>
        <p className="page__subtitle">Every change of state, newest first.</p>
      </div>
      {history.isPending && <p className="loading">Loading history…</p>}
      {history.isError && <ErrorState error={history.error} />}
      {history.isSuccess && changes.length === 0 && <p className="empty">No rule has changed state yet.</p>}
      {changes.length > 0 && <AlertTable label="Alert history" alerts={changes} time="When" />}
      {history.hasNextPage && (
        <button
          type="button"
          className="load-more"
          disabled={history.isFetchingNextPage}
          onClick={() => void history.fetchNextPage()}
        >
          {history.isFetchingNextPage ? 'Loading…' : 'Load more'}
        </button>
      )}
    </section>
  )
}

// AlertTable lists state changes. Each links to the service overview at the
// time it happened, where the change can be seen on the charts.
function AlertTable({ label, alerts, time }: { label: string; alerts: Alert[]; time: string }) {
  return (
    <div className="table-wrap">
      <table className="results" aria-label={label}>
        <thead>
          <tr>
            <th scope="col">Alert</th>
            <th scope="col">State</th>
            <th scope="col" className="results__number">
              Value
            </th>
            <th scope="col" className="results__number">
              {time}
            </th>
            <th scope="col">
              <span className="sr-only">Links</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {alerts.map((a) => (
            <tr key={a.id} className={a.state === 'firing' ? 'results__row--bad' : undefined}>
              <td>
                <Link className="strong-link" to={alertRulePath(a.rule_id)}>
                  {a.rule_name}
                </Link>
                <div className="cell-note">{a.service}</div>
              </td>
              <td>
                <AlertStateBadge state={a.state} />
                {a.cause === 'rule_changed' && <div className="cell-note">the rule was edited</div>}
              </td>
              <td className="results__number" title={a.query || undefined}>
                {formatAlertValue(a)}
              </td>
              <td className="results__number">{formatDateTime(a.observed_at)}</td>
              <td>
                <Link to={servicesPath(overviewRange(a.observed_at))}>Overview</Link>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

// EvaluatorState says when rules were last evaluated, and warns when the
// evaluator has stopped: then no state on this page is current.
function EvaluatorState() {
  const status = useStatus()
  const report = status.data
  const alerting = report?.alerting
  if (!report || !alerting) {
    return null
  }
  if (evaluatorStalled(report)) {
    return (
      <p className="notice notice--bad" role="alert">
        <AlertIcon />
        <span>
          Rules have not been evaluated since {formatDateTime(alerting.last_evaluation_at ?? report.checked_at)}, so
          the states below may be out of date. Check the API's logs; the evaluator runs inside it.
        </span>
      </p>
    )
  }
  return (
    <p className="card__meta">
      Evaluated every {alerting.interval_seconds} s
      {alerting.last_evaluation_at
        ? `, last at ${formatDateTime(alerting.last_evaluation_at)}.`
        : '. The first evaluation has not run yet.'}
    </p>
  )
}
