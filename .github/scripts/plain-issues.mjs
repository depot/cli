import {appendFile, readFile} from 'node:fs/promises'
import {setTimeout as delay} from 'node:timers/promises'
import {pathToFileURL} from 'node:url'

const depot = 'https://api.depot.dev/v1/support/github-issues'
const github = 'https://api.github.com/repos/depot/cli'
const receiptPattern = /^[0-9a-f]{64}$/
const actionsBotID = 41898282

async function request(url, options = {}) {
  const res = await fetch(url, {...options, redirect: 'manual', signal: AbortSignal.timeout(35_000)})
  if (!res.ok) {
    // Response bodies can contain the message itself. Keep public workflow logs to status codes.
    const error = new Error(`${new URL(url).hostname} returned HTTP ${res.status}`)
    error.status = res.status
    throw error
  }
  return res
}

async function retry(operation) {
  for (let attempt = 1; ; attempt++) {
    try {
      return await operation()
    } catch (error) {
      if (
        attempt === 4 ||
        error.cause === 'target-changed' ||
        (error.status && error.status < 500 && ![408, 429].includes(error.status))
      )
        throw error
      await delay(2000 * attempt)
    }
  }
}

async function depotRequest(path, payload) {
  const url = new URL(process.env.ACTIONS_ID_TOKEN_REQUEST_URL)
  url.searchParams.set('audience', depot)
  const {value} = await (
    await request(url, {
      headers: {authorization: `Bearer ${process.env.ACTIONS_ID_TOKEN_REQUEST_TOKEN}`},
    })
  ).json()
  return request(depot + path, {
    method: payload === undefined ? 'GET' : 'POST',
    headers: {authorization: `Bearer ${value}`, 'content-type': 'application/json'},
    body: payload === undefined ? undefined : JSON.stringify(payload),
  })
}

function githubRequest(path, payload) {
  return request(github + path, {
    method: payload === undefined ? 'GET' : 'POST',
    headers: {
      authorization: `Bearer ${process.env.GITHUB_TOKEN}`,
      accept: 'application/vnd.github+json',
      'content-type': 'application/json',
      'x-github-api-version': '2022-11-28',
    },
    body: payload === undefined ? undefined : JSON.stringify(payload),
  })
}

export function intakePayload(event) {
  const {issue, comment, repository} = event
  if (
    repository.id !== 416059533 ||
    repository.owner.id !== 68166601 ||
    repository.visibility !== 'public' ||
    repository.full_name !== 'depot/cli' ||
    issue.pull_request
  )
    return
  if (comment ? event.action !== 'created' : event.action !== 'opened') return
  if (comment?.user.id === actionsBotID && /<!-- depot-plain:[0-9a-f]{64} -->$/.test(comment.body)) return
  const post = ({id, user, body}) => ({id, user: {id: user.id, login: user.login}, body})
  return {issue: {...post(issue), title: issue.title, number: issue.number}, ...(comment && {comment: post(comment)})}
}

async function publish(id, reply) {
  // Check again at delivery time: a public repository or an issue may have moved since intake.
  const repo = await (await githubRequest('')).json()
  if (repo.id !== 416059533 || repo.owner.id !== 68166601 || repo.visibility !== 'public')
    throw new Error('Repository changed', {cause: 'target-changed'})
  const path = `/issues/${reply.issueNumber}`
  const issue = await (await githubRequest(path)).json()
  if (issue.pull_request || issue.id !== reply.issueID) throw new Error('Issue changed', {cause: 'target-changed'})
  const marker = `<!-- depot-plain:${id} -->`
  for (let page = 1; ; page++) {
    const comments = await (await githubRequest(`${path}/comments?per_page=100&page=${page}`)).json()
    const previous = comments.find((c) => c.user?.id === actionsBotID && c.body?.endsWith(marker))
    if (previous) return previous.id
    if (comments.length < 100) break
  }
  if (repo.archived || issue.locked) throw new Error('Issue is read-only', {cause: 'target-changed'})
  const created = await (await githubRequest(path + '/comments', {body: `${reply.body}\n\n${marker}`})).json()
  return created.id
}

export async function deliver(id) {
  if (!receiptPattern.test(id)) throw new Error('Invalid receipt')
  const path = `/replies/${id}`
  const reply = await retry(async () => (await depotRequest(path)).json())
  if (reply.delivered) return
  let commentID
  try {
    // Reconcile on every attempt, including an ambiguous POST or a lost acknowledgement.
    commentID = await retry(() => publish(id, reply))
  } catch (error) {
    const permanent = error.cause === 'target-changed' || [301, 308, 404, 410, 422].includes(error.status)
    await retry(() => depotRequest(path + '/result', {status: 'failed', permanent}))
    throw error
  }
  await retry(() => depotRequest(path + '/result', {status: 'delivered', commentID}))
}

// A rerun retains the original event, including the body of an issue or comment that was edited later.
export async function recoverIntake() {
  const since = new Date(Date.now() - 7 * 24 * 60 * 60 * 1000).toISOString()
  const errors = []
  for (const event of ['issues', 'issue_comment']) {
    const query = new URLSearchParams({
      event,
      branch: 'main',
      status: 'failure',
      created: '>=' + since,
      per_page: '100',
    })
    const path = '/actions/workflows/plain-issues.yml/runs?' + query
    const {workflow_runs: runs} = await retry(async () => (await githubRequest(path)).json())
    for (const run of runs) {
      // Space out repeated failures so a long outage doesn't exhaust GitHub's rerun limit.
      const backoff = Math.min(24 * 60, 2 ** (run.run_attempt - 1) * 15) * 60_000
      if (Date.now() - Date.parse(run.updated_at) < backoff) continue
      try {
        await githubRequest(`/actions/runs/${run.id}/rerun-failed-jobs`, {})
      } catch (error) {
        errors.push(error)
      }
    }
  }
  if (errors.length) throw new AggregateError(errors, 'Could not retry all failed intake runs')
}

async function main(mode) {
  if (mode === 'deliver') return deliver(process.env.RECEIPT)
  if (mode === 'recover-intake') return recoverIntake()
  const event = JSON.parse(await readFile(process.env.GITHUB_EVENT_PATH, 'utf8'))
  if (mode === 'intake') {
    const payload = intakePayload(event)
    if (payload) await retry(() => depotRequest('/events', payload))
  } else if (mode === 'pending') {
    const selected = event.inputs?.receipt
    const receipts = selected
      ? [selected]
      : await retry(async () => (await (await depotRequest('/pending')).json()).receipts)
    if (!Array.isArray(receipts) || !receipts.every((id) => typeof id === 'string' && receiptPattern.test(id)))
      throw new Error('Invalid reply receipts')
    await appendFile(process.env.GITHUB_OUTPUT, `receipts=${JSON.stringify(receipts)}\n`)
  } else {
    throw new Error('Unknown workflow operation')
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) await main(process.argv[2])
