import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, type ReactNode, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import {
  type AlertRule,
  type AlertRuleInput,
  type DraftErrors,
  type DraftField,
  type RuleDraft,
  type Signal,
  createRule,
  deleteRule,
  describeCondition,
  draftField,
  getRule,
  newDraft,
  readDraft,
  signalLabels,
  thresholdUnits,
  toDraft,
  updateRule,
} from '../api/alerts.ts'
import { ApiError, describeError } from '../api/client.ts'
import { listServices } from '../api/services.ts'
import { RuleStateBadge } from '../components/AlertBadges.tsx'
import { ErrorState } from '../components/ErrorState.tsx'
import { AlertIcon, InfoIcon } from '../components/Icons.tsx'
import { formatDateTime } from '../format.ts'
import { alertsPath } from '../links.ts'

export function NewAlertRulePage() {
  return <RuleEditor rule={null} />
}

export function EditAlertRulePage() {
  const { ruleId = '' } = useParams()
  const rule = useQuery({
    queryKey: ['alert-rule', ruleId],
    queryFn: ({ signal }) => getRule(ruleId, signal),
  })

  if (rule.isPending) {
    return <p className="loading">Loading rule…</p>
  }
  if (rule.isError) {
    const missing =
      rule.error instanceof ApiError && (rule.error.code === 'not_found' || rule.error.code === 'invalid_argument')
    return (
      <section className="page">
        <div className="page__header">
          <div className="page__title">
            <p className="eyebrow">Alert rule</p>
            <h1>{ruleId}</h1>
          </div>
        </div>
        {missing ? (
          <p className="empty" role="alert">
            There is no alert rule {ruleId}.
          </p>
        ) : (
          <ErrorState error={rule.error} />
        )}
        <p>
          <Link to={alertsPath}>All alerts</Link>
        </p>
      </section>
    )
  }
  // Keyed by version, so a form is never filled from a rule that changed
  // under it.
  return <RuleEditor key={rule.data.updated_at} rule={rule.data} />
}

const signals: Signal[] = ['error_rate', 'latency_p95', 'request_rate']

const signalHints: Record<Signal, string> = {
  error_rate: 'The share of requests answered with a 5xx status.',
  latency_p95: 'The time within which 95% of requests are answered.',
  request_rate: 'Requests per second. "Below" catches a service that goes quiet.',
}

function RuleEditor({ rule }: { rule: AlertRule | null }) {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState<RuleDraft>(rule ? toDraft(rule) : newDraft)
  const [errors, setErrors] = useState<DraftErrors>({})
  const [confirmingDelete, setConfirmingDelete] = useState(false)

  // Services seen in the last hour, offered as suggestions. A rule may name
  // a service that has not reported yet, so any name is accepted.
  const services = useQuery({
    queryKey: ['alert-rule-services'],
    queryFn: ({ signal }) => {
      const to = new Date()
      return listServices(new Date(to.getTime() - 60 * 60_000), to, signal)
    },
    staleTime: 60_000,
  })

  function done() {
    void queryClient.invalidateQueries({ queryKey: ['alert-rules'] })
    void queryClient.invalidateQueries({ queryKey: ['alerts'] })
    void queryClient.invalidateQueries({ queryKey: ['alert-rule'] })
    navigate(alertsPath)
  }

  const save = useMutation({
    mutationFn: (input: AlertRuleInput) => (rule ? updateRule(rule.id, input) : createRule(input)),
    onSuccess: done,
    onError: (err) => setErrors(fieldErrors(err)),
  })
  const remove = useMutation({
    mutationFn: () => deleteRule(rule?.id ?? 0),
    onSuccess: done,
  })

  function set<K extends DraftField>(field: K, value: RuleDraft[K]) {
    setDraft((d) => ({ ...d, [field]: value }))
    setErrors((e) => ({ ...e, [field]: undefined }))
  }

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const read = readDraft(draft)
    if ('errors' in read) {
      setErrors(read.errors)
      return
    }
    setErrors({})
    save.mutate(read.input)
  }

  const preview = readDraft(draft)
  const unit = thresholdUnits[draft.signal].label
  // An error the fields already show needs no second line under the form.
  const formError = save.isError && Object.keys(fieldErrors(save.error)).length === 0 ? save.error : null

  return (
    <section className="page page--form">
      <div className="page__header">
        <div className="page__title">
          <p className="eyebrow">
            <Link to={alertsPath}>Alerts</Link>
          </p>
          <h1>{rule ? rule.name : 'New alert rule'}</h1>
          {rule && (
            <div className="page__meta">
              <RuleStateBadge rule={rule} />
              {rule.active_since && <span>since {formatDateTime(rule.active_since)}</span>}
              <span>
                {rule.last_evaluated_at ? `evaluated ${formatDateTime(rule.last_evaluated_at)}` : 'not evaluated yet'}
              </span>
            </div>
          )}
        </div>
      </div>

      {rule?.last_error && (
        <p className="notice notice--bad">
          <AlertIcon />
          <span>
            The last evaluation failed, so the state above is the one from before: {rule.last_error}
          </span>
        </p>
      )}

      <form className="card rule-form" aria-label={rule ? 'Edit rule' : 'New rule'} noValidate onSubmit={submit}>
        <div className="card__body form-grid">
          <Field id="rule-name" label="Name" error={errors.name} wide>
            <input
              {...inputProps('rule-name', errors.name)}
              value={draft.name}
              maxLength={128}
              placeholder="Checkout errors"
              onChange={(e) => set('name', e.target.value)}
            />
          </Field>
          <Field id="rule-service" label="Service" error={errors.service} wide>
            <input
              {...inputProps('rule-service', errors.service)}
              value={draft.service}
              list="rule-services"
              placeholder="demo-service"
              autoComplete="off"
              onChange={(e) => set('service', e.target.value)}
            />
            <datalist id="rule-services">
              {services.data?.map((s) => <option key={s.name} value={s.name} />)}
            </datalist>
          </Field>
          <Field id="rule-signal" label="Signal" error={errors.signal} hint={signalHints[draft.signal]}>
            <select
              {...inputProps('rule-signal', errors.signal)}
              value={draft.signal}
              onChange={(e) => set('signal', e.target.value as Signal)}
            >
              {signals.map((s) => (
                <option key={s} value={s}>
                  {signalLabels[s]}
                </option>
              ))}
            </select>
          </Field>
          <div className="form-grid__pair">
            <Field id="rule-comparator" label="Fires when" error={errors.comparator}>
              <select
                {...inputProps('rule-comparator', errors.comparator)}
                value={draft.comparator}
                onChange={(e) => set('comparator', e.target.value === '<' ? '<' : '>')}
              >
                <option value=">">above</option>
                <option value="<">below</option>
              </select>
            </Field>
            <Field id="rule-threshold" label={`Threshold (${unit})`} error={errors.threshold}>
              <input
                {...inputProps('rule-threshold', errors.threshold)}
                type="number"
                inputMode="decimal"
                min={0}
                step="any"
                value={draft.threshold}
                onChange={(e) => set('threshold', e.target.value)}
              />
            </Field>
          </div>
          <Field
            id="rule-window"
            label="Window (minutes)"
            error={errors.window}
            hint="The signal is averaged over this window, 1 to 60 minutes."
          >
            <input
              {...inputProps('rule-window', errors.window)}
              type="number"
              min={1}
              max={60}
              step="any"
              value={draft.window}
              onChange={(e) => set('window', e.target.value)}
            />
          </Field>
          <Field
            id="rule-for"
            label="For (minutes)"
            error={errors.for}
            hint="How long the condition must hold before the rule fires. 0 fires at once."
          >
            <input
              {...inputProps('rule-for', errors.for)}
              type="number"
              min={0}
              max={60}
              step="any"
              value={draft.for}
              onChange={(e) => set('for', e.target.value)}
            />
          </Field>
          <label className="toggle form-grid__wide">
            <input type="checkbox" checked={draft.enabled} onChange={(e) => set('enabled', e.target.checked)} />
            Enabled
          </label>
        </div>

        <div className="card__body rule-form__footer">
          <p className="rule-form__preview" aria-live="polite">
            {'input' in preview ? `Fires when ${lowerFirst(describeCondition(preview.input))}.` : 'Fill in every field to see when this rule fires.'}
          </p>
          {rule && (
            <p className="notice">
              <InfoIcon />
              <span>
                Saving resets the rule to ok. If it is pending or firing, its alert resolves and the condition is
                checked afresh.
              </span>
            </p>
          )}
          {formError && (
            <p className="form-error" role="alert">
              {describeError(formError)}
            </p>
          )}
          <div className="form-actions">
            <button type="submit" className="button--primary" disabled={save.isPending}>
              {save.isPending ? 'Saving…' : rule ? 'Save changes' : 'Create rule'}
            </button>
            <Link className="button-link" to={alertsPath}>
              Cancel
            </Link>
          </div>
        </div>
      </form>

      {rule && (
        <div className="danger-zone">
          {confirmingDelete ? (
            <>
              <p>
                Delete <strong>{rule.name}</strong> and its alert history? This cannot be undone.
              </p>
              <div className="form-actions">
                <button type="button" className="button--danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
                  {remove.isPending ? 'Deleting…' : 'Delete rule'}
                </button>
                <button type="button" className="button--ghost" onClick={() => setConfirmingDelete(false)}>
                  Keep it
                </button>
              </div>
            </>
          ) : (
            <button type="button" className="button--ghost" onClick={() => setConfirmingDelete(true)}>
              Delete this rule…
            </button>
          )}
          {remove.isError && (
            <p className="form-error" role="alert">
              Deleting failed: {describeError(remove.error)}
            </p>
          )}
        </div>
      )}
    </section>
  )
}

function Field({
  id,
  label,
  error,
  hint,
  wide,
  children,
}: {
  id: string
  label: string
  error?: string
  hint?: string
  wide?: boolean
  children: ReactNode
}) {
  return (
    <div className={wide ? 'field form-grid__wide' : 'field'}>
      <label htmlFor={id}>{label}</label>
      {children}
      {error ? (
        <p id={`${id}-error`} className="field__error">
          {label} {error}.
        </p>
      ) : (
        hint && <p className="field__hint">{hint}</p>
      )}
    </div>
  )
}

function inputProps(id: string, error: string | undefined) {
  return {
    id,
    'aria-invalid': error ? true : undefined,
    'aria-describedby': error ? `${id}-error` : undefined,
  }
}

// fieldErrors maps the API's field errors onto the form. One the form has
// no field for is left to the message under the form.
function fieldErrors(err: unknown): DraftErrors {
  const out: DraftErrors = {}
  if (err instanceof ApiError && err.code === 'invalid_argument') {
    for (const f of err.fields) {
      const field = draftField(f.field)
      if (field) {
        out[field] = f.message
      }
    }
  }
  return out
}

function lowerFirst(s: string): string {
  // "p95 latency" is already lower case; "Error rate" reads "error rate".
  return s.charAt(0).toLowerCase() + s.slice(1)
}
