import type { JobRun, JobTests, ReportCase, Verdict } from '../src/api.ts'
import { ago } from './data.ts'

/** The same numbers each time, between 0 and 1. */
const dice = (n: number) => { const x = Math.sin(n * 12.9898) * 43758.5453; return x - Math.floor(x) }
const round = (n: number) => Math.round(n * 1000) / 1000

const names: Record<string, string[]> = {
  'login.spec.ts › Sign in': ['signs in with a password', 'signs in with a link', 'refuses a wrong password', 'keeps the address that was asked for', 'signs out everywhere', 'locks an account after ten tries'],
  'catalogue.spec.ts › Catalogue': ['shows the first page', 'loads more while scrolling', 'filters by size and colour', 'sorts by price', 'keeps the filter after going back', 'shows a product without a picture', 'names what is sold out'],
  'search.spec.ts › Search': ['finds a product by its name', 'finds a product with a typo', 'suggests while typing', 'says when nothing was found', 'opens a product with the keyboard', 'searches in a category'],
  'checkout.spec.ts › Checkout': ['pays with a new card', 'pays with a saved card', 'pays by invoice', 'refuses an expired card', 'asks for a second address', 'adds a gift message', 'sends a confirmation', 'recovers after the payment page was closed'],
  'account.spec.ts › Account': ['changes the name', 'changes the mail address', 'lists the orders', 'downloads an invoice', 'sends an order back', 'deletes the account'],
}
const trace = (what: string, expected: string, got: string, at: string) => `${what}

Expected: "${expected}"
Received: "${got}"
Timeout:  5000ms

Call log:
  - Expect "toHaveText" with timeout 5000ms
  - waiting for getByRole('listitem').first()
    9 × locator resolved to <li class="search">${got}</li>
      - unexpected value "${got}"

  39 |   await page.reload()
  40 |   await signIn(page, customer)
> 41 |   await expect(page.getByRole('listitem').first()).toHaveText('${expected}')
     |                                                    ^
  42 | })

    at ${at}`

/** What the verdict in data.ts sums up, as the reports of its two runs. */
function browserTests(second: boolean, good: boolean): ReportCase[] {
  const plain = Object.entries(names).flatMap(([suite, list], s) => list.map((name, i): ReportCase => {
    const main = round(1 + dice(s * 20 + i) * 9)
    const slow = name === 'pays by invoice' ? 11.4 : name === 'loads more while scrolling' ? 4.2 : 0
    return { class: suite, name, result: 'passed', seconds: round(main * (0.9 + dice(s * 7 + i + (second ? 50 : 0)) * 0.25) + slow), main: 'passed', main_seconds: main, other: good ? undefined : 'passed' }
  }))
  const skipped = ['sends a push message', 'opens the shop from a home screen', 'shares a search'].map((name): ReportCase => ({ class: 'phone.spec.ts › Phone', name, result: 'skipped', message: 'only on a real phone', main: 'skipped', other: good ? undefined : 'skipped' }))
  const cart = ['adds a product', 'removes a product', 'keeps the cart after signing in', 'refuses more than there are'].map((name, i): ReportCase => ({ class: 'cart.spec.ts › Cart', name, result: 'passed', seconds: round(2 + dice(i)), main: 'passed', main_seconds: 2.1, other: good ? undefined : 'passed' }))
  const both = good ? undefined : 'failed'
  const outcome = good ? 'passed' : 'failed'
  const failure = <T extends object>(f: T) => (good ? {} : f)
  return [
    ...plain,
    { class: 'searches.spec.ts › Saved searches › as a customer who has bought something before', name: 'keeps a search after signing in again', result: outcome, seconds: good ? 4.2 : 9.841, main: 'absent', other: both, ...failure({
      message: 'searches.spec.ts:33:5 › keeps a search after signing in again',
      details: trace('Error: expect(locator).toHaveText(expected) failed', 'Winter jackets', 'Something went wrong', 'searches.spec.ts:41:52'),
      files: ['test-results/searches-keeps-a-search/test-failed-1.png', 'test-results/searches-keeps-a-search-phone/test-failed-1.png', 'test-results/searches-keeps-a-search/answer.txt', 'test-results/searches-keeps-a-search/trace.zip'],
    }) },
    { class: 'searches.spec.ts › Saved searches', name: 'GET /api/v1/customers/8812/saved-searches?with=notifications&sort=created_at:desc answers with every search of the customer', result: outcome, seconds: 0.212, main: 'passed', main_seconds: 0.187, other: both, ...failure({ message: 'expected status 200, got 500', files: ['answers/saved-searches.txt'] }) },
    { class: 'searches.spec.ts › Saved searches', name: 'deletes a search', result: 'passed', seconds: 2.4, main: 'absent', other: good ? undefined : 'passed' },
    { class: 'searches.spec.ts › Saved searches', name: 'names a search', result: 'passed', seconds: 1.9, main: 'absent', other: good ? undefined : 'passed' },
    ...cart,
    { class: 'cart.spec.ts › Cart', name: 'counts the items', result: second || good ? 'passed' : 'failed', seconds: second || good ? 2.2 : 5.03, main: 'passed', main_seconds: 2.1, other: good ? undefined : second ? 'failed' : 'passed', ...(second || good ? {} : { message: 'Timeout 5000ms exceeded', details: 'Error: Timeout 5000ms exceeded\n    at cart.spec.ts:18:11' }) },
    { class: 'login.spec.ts › Sign in', name: 'remembers the language', result: outcome, seconds: 3.1, main: good ? 'passed' : 'failed', main_seconds: 2.9, other: both, ...failure({ message: "expected 'de', got 'en'" }) },
    ...skipped,
  ]
}

function huge(): ReportCase[] {
  const words = ['adds', 'rounds', 'converts', 'refuses', 'groups', 'sorts', 'parses', 'prints', 'merges', 'splits']
  return Array.from({ length: 10_000 }, (_, i): ReportCase => {
    const suite = Math.floor(i / 25) % 180
    const seconds = round(dice(i) ** 6 * 8)
    const failed = i % 1250 === 700
    return {
      class: `com.example.shop.billing.module${String(suite).padStart(3, '0')}.InvoiceCalculatorTest`, name: `${words[i % 10]} amounts of ${i} cents in every currency`,
      result: failed ? 'failed' : i % 97 === 0 ? 'skipped' : 'passed', seconds, main: i % 500 === 1 ? 'absent' : 'passed', main_seconds: i % 500 === 1 ? undefined : round(i % 900 === 2 ? seconds / 4 : seconds * 0.95),
      ...(failed && { message: `expected: <${i}> but was: <${i + 1}>`, details: `org.opentest4j.AssertionFailedError: expected: <${i}> but was: <${i + 1}>\n${Array.from({ length: 12 }, (_, k) => `\tat com.example.shop.billing.Step${k}.run(Step${k}.java:${k * 7 + 11})`).join('\n')}` }),
    }
  })
}

const odd: ReportCase[] = ['answers on every address', 'has a certificate', 'sends mail'].map((name, i) => ({ name, result: 'passed', seconds: 0.02 * (i + 1) }))

export function jobTests(run: JobRun, all: JobRun[], verdict?: Verdict): JobTests {
  const nothing = { run, counts: { total: 0, passed: 0, failed: 0, skipped: 0 }, cases: [], files: [], runs: [] }
  if (run.state === 'running') return { ...nothing, report: 'pending' }
  if (!run.report_ref) return { ...nothing, report: 'none' }
  if (run.report_ref === 'gone') return { ...nothing, report: 'gone' }
  if (run.report_ref === 'unreadable') return { ...nothing, report: 'unreadable', files: ['report-not-kept.txt'] }
  const runs = verdict?.jobs.find((j) => j.runs.includes(run.id))?.runs.filter((id) => all.some((r) => r.id === id)) ?? []
  const cases = run.report_ref === 'huge' ? huge() : run.report_ref === 'odd' ? odd : browserTests(runs[1] === run.id, run.state === 'succeeded')
  const counts = { ...nothing.counts, total: cases.length }
  for (const c of cases) counts[c.result]++
  return {
    run, report: 'read', counts, cases, seconds: cases.reduce((n, c) => n + (c.seconds ?? 0), 0), files: runs.length > 1 ? ['server.log'] : [], runs,
    main: run.report_ref === 'odd' ? undefined : { at: ago(60 * 9) },
  }
}
