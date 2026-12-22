import { cleanup, fireEvent, screen, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { Alert, AlertRule } from '../api/alerts.ts'
import { apiError, fakeApi, healthy, loggedIn } from '../test/fakeApi.ts'
import { renderApp } from '../test/renderApp.tsx'

function rule(id: number, overrides: Partial<AlertRule> = {}): AlertRule {
  return {
    id,
    name: `Rule ${id}`,
    service: 'demo-service',
    signal: 'error_rate',
    comparator: '>',
    threshold: 0.05,
    window_seconds: 300,
    for_seconds: 120,
    enabled: true,
    state: 'ok',
    active_since: null,
    last_evaluated_at: '2026-12-22T10:00:00Z',
    last_error: null,
    created_at: '2026-12-22T09:00:00Z',
    updated_at: '2026-12-22T09:00:00Z',
    ...overrides,
  }
}

const errorQuery =
  'sum by (service_name) (rate(http_server_request_duration_seconds_count{service_name="demo-service",http_response_status_code=~"5.."}[5m]))'

function alert(id: number, overrides: Partial<Alert> = {}): Alert {
  return {
    id,
    rule_id: 1,
    rule_name: 'Checkout errors',
    service: 'demo-service',
    state: 'firing',
    cause: 'evaluation',
    value: 0.125,
    query: errorQuery,
    observed_at: '2026-12-22T10:00:00Z',
    ...overrides,
  }
}

const firing = alert(3)
const pending = alert(2, { rule_id: 2, rule_name: 'Slow checkout', state: 'pending', value: 0.07 })

function alertsApi(options: { rules?: AlertRule[]; active?: Alert[]; all?: (cursor: string | null) => object }) {
  return fakeApi({
    ...loggedIn,
    'GET /api/v1/alert-rules': { body: { rules: options.rules ?? [] } },
    'GET /api/v1/alerts': ({ url }) => {
      if (url.searchParams.get('state') === 'active') {
        return { body: { alerts: options.active ?? [], next_cursor: null } }
      }
      return { body: options.all?.(url.searchParams.get('cursor')) ?? { alerts: [], next_cursor: null } }
    },
  })
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('alerts page', () => {
  it('lists active alerts, each linking to the overview at the time it changed', async () => {
    alertsApi({ rules: [rule(1, { state: 'firing' }), rule(2, { state: 'pending' })], active: [firing, pending] })
    renderApp('/alerts')
    const table = await screen.findByRole('table', { name: 'Active alerts' })
    const rows = within(table).getAllByRole('row').slice(1)
    expect(rows).toHaveLength(2)
    expect(within(rows[0]).getByText('firing').className).toContain('badge--error')
    expect(within(rows[1]).getByText('pending').className).toContain('badge--warn')
    expect(within(rows[0]).getByText('12.5%').getAttribute('title')).toBe(errorQuery)
    // A firing alert marks its row.
    expect(rows.map((r) => r.className)).toEqual(['results__row--bad', ''])
    expect(within(rows[0]).getByRole('link', { name: 'Checkout errors' }).getAttribute('href')).toBe('/alerts/rules/1')
    expect(within(rows[0]).getByRole('link', { name: 'Overview' }).getAttribute('href')).toMatch(
      /^\/services\?from=2026-12-22T09%3A30%3A00\.000Z&to=/,
    )
  })

  it('says all is clear when rules exist and none is active', async () => {
    alertsApi({ rules: [rule(1)] })
    renderApp('/alerts')
    expect(await screen.findByText('No alert is firing or pending.')).toBeTruthy()
  })

  it('invites a first rule when there are none', async () => {
    alertsApi({})
    renderApp('/alerts')
    expect(await screen.findByText(/Nothing is watched yet/)).toBeTruthy()
    expect(screen.getByRole('link', { name: 'Create the first one' }).getAttribute('href')).toBe('/alerts/rules/new')
    expect(screen.queryByText('No alert is firing or pending.')).toBeNull()
  })

  it('shows each rule’s condition, state and evaluation', async () => {
    alertsApi({
      rules: [
        rule(1, { name: 'Checkout errors', state: 'firing', active_since: '2026-12-22T09:55:00Z' }),
        rule(2, { name: 'Quiet shop', signal: 'request_rate', comparator: '<', threshold: 1, for_seconds: 0, enabled: false }),
        rule(3, { name: 'Slow', signal: 'latency_p95', threshold: 0.5, last_error: 'metrics store unavailable' }),
      ],
    })
    renderApp('/alerts')
    const table = await screen.findByRole('table', { name: 'Alert rules' })
    const rows = within(table).getAllByRole('row').slice(1)
    const cells = rows.map((r) => within(r).getAllByRole('cell').map((c) => c.textContent))
    expect(cells[0][1]).toBe('Error rate above 5% over 5 min, for 2 min')
    expect(cells[0][2]).toMatch(/^firingsince /)
    expect(cells[1][1]).toBe('Request rate below 1 req/s over 5 min')
    expect(cells[1][2]).toBe('disabled')
    expect(within(rows[2]).getByText('last evaluation failed').getAttribute('title')).toBe('metrics store unavailable')
  })

  it('pages through the history, newest first', async () => {
    const api = alertsApi({
      rules: [rule(1)],
      all: (cursor) =>
        cursor === 'c1'
          ? { alerts: [alert(1, { state: 'pending', value: 0.06 })], next_cursor: null }
          : {
              alerts: [
                alert(3, { state: 'resolved', cause: 'rule_changed', value: null, query: '' }),
                alert(2, { state: 'firing' }),
              ],
              next_cursor: 'c1',
            },
    })
    renderApp('/alerts')
    const table = await screen.findByRole('table', { name: 'Alert history' })
    expect(within(table).getByText('the rule was edited')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Load more' }))
    await vi.waitFor(() =>
      expect(within(screen.getByRole('table', { name: 'Alert history' })).getAllByRole('row')).toHaveLength(4),
    )
    expect(api.sent().filter((r) => r.includes('state=all'))).toEqual([
      'GET /api/v1/alerts?state=all',
      'GET /api/v1/alerts?state=all&cursor=c1',
    ])
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull()
  })

  it('reports a database outage instead of empty lists', async () => {
    fakeApi({
      ...loggedIn,
      'GET /api/v1/alert-rules': apiError(503, 'database_unavailable'),
      'GET /api/v1/alerts': apiError(503, 'database_unavailable'),
    })
    renderApp('/alerts')
    await vi.waitFor(() => expect(screen.getAllByRole('alert')).toHaveLength(3))
    expect(screen.queryByText(/No rules yet/)).toBeNull()
  })

  it('says when rules were last evaluated, and warns when the evaluator stopped', async () => {
    const api = {
      'GET /api/v1/alert-rules': { body: { rules: [rule(1)] } },
      'GET /api/v1/alerts': { body: { alerts: [], next_cursor: null } },
    }
    fakeApi({
      ...loggedIn,
      ...api,
      'GET /api/v1/status': {
        body: { ...healthy, alerting: { last_evaluation_at: '2026-10-29T23:59:45Z', interval_seconds: 30 } },
      },
    })
    renderApp('/alerts')
    expect(await screen.findByText(/^Evaluated every 30 s, last at/)).toBeTruthy()
    cleanup()

    fakeApi({
      ...loggedIn,
      ...api,
      // Checked at midnight; last evaluated two minutes before: four runs missed.
      'GET /api/v1/status': {
        body: { ...healthy, alerting: { last_evaluation_at: '2026-10-29T23:58:00Z', interval_seconds: 30 } },
      },
    })
    renderApp('/alerts')
    expect((await screen.findByText(/^Rules have not been evaluated since/)).closest('p')?.className).toContain(
      'notice--bad',
    )
  })
})

describe('alert rule form', () => {
  const services = { 'GET /api/v1/services': { body: { services: [] } } }

  it('creates a rule from the units a person types', async () => {
    const api = fakeApi({
      ...loggedIn,
      ...services,
      'POST /api/v1/alert-rules': ({ body }) => ({ status: 201, body: { ...rule(9), ...(body as object) } }),
      'GET /api/v1/alert-rules': { body: { rules: [] } },
      'GET /api/v1/alerts': { body: { alerts: [], next_cursor: null } },
    })
    const app = renderApp('/alerts/rules/new')
    const form = await screen.findByRole('form', { name: 'New rule' })
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'Slow checkout' } })
    fireEvent.change(within(form).getByLabelText('Service'), { target: { value: 'demo-service' } })
    fireEvent.change(within(form).getByLabelText('Signal'), { target: { value: 'latency_p95' } })
    fireEvent.change(within(form).getByLabelText('Threshold (ms)'), { target: { value: '750' } })
    fireEvent.change(within(form).getByLabelText('For (minutes)'), { target: { value: '0.5' } })
    expect(within(form).getByText('Fires when p95 latency above 750 ms over 5 min, for 30 s.')).toBeTruthy()

    fireEvent.click(within(form).getByRole('button', { name: 'Create rule' }))
    await vi.waitFor(() => expect(app.location()).toBe('/alerts'))
    const sent = api.requests.find((r) => r.method === 'POST')
    expect(sent?.body).toEqual({
      name: 'Slow checkout',
      service: 'demo-service',
      signal: 'latency_p95',
      comparator: '>',
      threshold: 0.75,
      window_seconds: 300,
      for_seconds: 30,
      enabled: true,
    })
  })

  it('marks invalid fields before sending anything', async () => {
    const api = fakeApi({ ...loggedIn, ...services })
    renderApp('/alerts/rules/new')
    const form = await screen.findByRole('form', { name: 'New rule' })
    fireEvent.change(within(form).getByLabelText('Threshold (%)'), { target: { value: '120' } })
    fireEvent.click(within(form).getByRole('button', { name: 'Create rule' }))
    const name = within(form).getByLabelText('Name')
    expect(name.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(name.getAttribute('aria-describedby') ?? '')?.textContent).toBe('Name is required.')
    expect(within(form).getByText('Threshold (%) must be at most 100%.')).toBeTruthy()
    expect(api.requests.some((r) => r.method === 'POST')).toBe(false)
  })

  it('shows the API’s field errors on the fields they name (AC-6.3)', async () => {
    fakeApi({
      ...loggedIn,
      ...services,
      'POST /api/v1/alert-rules': {
        status: 400,
        body: {
          error: {
            code: 'invalid_argument',
            message: 'invalid rule',
            fields: [{ field: 'service', message: 'must be 1 to 256 bytes of printable text' }],
          },
        },
      },
    })
    renderApp('/alerts/rules/new')
    const form = await screen.findByRole('form', { name: 'New rule' })
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'x' } })
    fireEvent.change(within(form).getByLabelText('Service'), { target: { value: 'bad' } })
    fireEvent.click(within(form).getByRole('button', { name: 'Create rule' }))
    expect(await within(form).findByText('Service must be 1 to 256 bytes of printable text.')).toBeTruthy()
    // Shown once, on its field.
    expect(within(form).queryByRole('alert')).toBeNull()
  })

  it('edits a rule, saying that saving resets it', async () => {
    const api = fakeApi({
      ...loggedIn,
      ...services,
      'GET /api/v1/alert-rules/1': {
        body: rule(1, { name: 'Checkout errors', state: 'firing', active_since: '2026-12-22T09:55:00Z' }),
      },
      'PUT /api/v1/alert-rules/1': ({ body }) => ({ body: { ...rule(1), ...(body as object) } }),
      'GET /api/v1/alert-rules': { body: { rules: [] } },
      'GET /api/v1/alerts': { body: { alerts: [], next_cursor: null } },
    })
    const app = renderApp('/alerts/rules/1')
    expect(await screen.findByRole('heading', { level: 1, name: 'Checkout errors' })).toBeTruthy()
    const form = screen.getByRole('form', { name: 'Edit rule' })
    expect((within(form).getByLabelText('Threshold (%)') as HTMLInputElement).value).toBe('5')
    expect(within(form).getByText(/Saving resets the rule to ok/)).toBeTruthy()
    fireEvent.click(within(form).getByLabelText('Enabled'))
    fireEvent.click(within(form).getByRole('button', { name: 'Save changes' }))
    await vi.waitFor(() => expect(app.location()).toBe('/alerts'))
    expect(api.requests.find((r) => r.method === 'PUT')?.body).toMatchObject({ threshold: 0.05, enabled: false })
  })

  it('deletes a rule only after a second click', async () => {
    const api = fakeApi({
      ...loggedIn,
      ...services,
      'GET /api/v1/alert-rules/1': { body: rule(1, { name: 'Checkout errors' }) },
      'DELETE /api/v1/alert-rules/1': { status: 204 },
      'GET /api/v1/alert-rules': { body: { rules: [] } },
      'GET /api/v1/alerts': { body: { alerts: [], next_cursor: null } },
    })
    const app = renderApp('/alerts/rules/1')
    fireEvent.click(await screen.findByRole('button', { name: 'Delete this rule…' }))
    expect(api.requests.some((r) => r.method === 'DELETE')).toBe(false)
    expect(screen.getByText(/and its alert history\?/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Delete rule' }))
    await vi.waitFor(() => expect(app.location()).toBe('/alerts'))
    expect(api.sent()).toContain('DELETE /api/v1/alert-rules/1')
  })

  it('says when a rule does not exist', async () => {
    fakeApi({ ...loggedIn, 'GET /api/v1/alert-rules/99': apiError(404, 'not_found') })
    renderApp('/alerts/rules/99')
    expect(await screen.findByText('There is no alert rule 99.')).toBeTruthy()
    expect(screen.getByRole('link', { name: 'All alerts' }).getAttribute('href')).toBe('/alerts')
  })
})
