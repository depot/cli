import assert from 'node:assert/strict'
import {afterEach, test} from 'node:test'
import {deliver, intakePayload, recoverIntake} from './plain-issues.mjs'

const repo = {id: 416059533, full_name: 'depot/cli', owner: {id: 68166601}, visibility: 'public'}
const issue = {id: 44, number: 17, title: 'CLI', body: 'issue', user: {id: 13, login: 'opener'}}
const id = 'a'.repeat(64)
const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

test('ingests issues and real follow-ups, excludes PRs, private repos, and the published comment echo', () => {
  const event = {repository: repo, issue, action: 'opened'}
  assert.deepEqual(intakePayload(event), {issue})
  assert.equal(intakePayload({...event, repository: {...repo, visibility: 'private'}}), undefined)
  assert.equal(intakePayload({...event, issue: {...issue, pull_request: {}}}), undefined)
  const comment = {
    id: 5,
    body: `text\n\n<!-- depot-plain:${id} -->`,
    user: {id: 41898282, login: 'github-actions[bot]'},
  }
  assert.equal(intakePayload({...event, action: 'created', comment}), undefined)
  const real = {...comment, user: issue.user}
  assert.deepEqual(intakePayload({...event, action: 'created', comment: real}), {issue, comment: real})
})

test('forwards a reply once and reconciles a retry even when the first acknowledgement went missing', async (t) => {
  t.mock.method(globalThis, 'fetch', async (url, opts) => {
    const path = new URL(url).pathname
    if (path === '/oidc') return Response.json({value: 'fixture'})
    if (path.endsWith('/result')) {
      acks.push(JSON.parse(opts.body))
      if (acks.length === 1) return new Response(null, {status: 422})
      return new Response(null, {status: 204})
    }
    if (path.endsWith('/' + id))
      return Response.json({issueID: 44, issueNumber: 17, body: 'Public reply', delivered: false})
    if (path === '/repos/depot/cli') return Response.json(repo)
    if (path.endsWith('/issues/17')) return Response.json(issue)
    if (path.endsWith('/comments') && opts.method === 'GET') return Response.json(comments)
    if (path.endsWith('/comments') && opts.method === 'POST') {
      const comment = {id: 99, user: {id: 41898282}, ...JSON.parse(opts.body)}
      comments.push(comment)
      return Response.json(comment)
    }
    assert.fail('Unexpected path ' + path)
  })
  const comments = []
  const acks = []
  const previous = process.env.ACTIONS_ID_TOKEN_REQUEST_URL
  process.env.ACTIONS_ID_TOKEN_REQUEST_URL = 'https://fixture.invalid/oidc'
  try {
    await assert.rejects(deliver(id), /422/)
    await deliver(id)
  } finally {
    if (previous === undefined) delete process.env.ACTIONS_ID_TOKEN_REQUEST_URL
    else process.env.ACTIONS_ID_TOKEN_REQUEST_URL = previous
  }
  assert.equal(comments.length, 1)
  assert.equal(comments[0].body, `Public reply\n\n<!-- depot-plain:${id} -->`)
  assert.deepEqual(acks, Array(2).fill({status: 'delivered', commentID: 99}))
})

test('scheduled recovery retries failed intake for both event types and backs off repeated failures', async (t) => {
  const latest = new Date().toISOString()
  const old = new Date(Date.now() - 2 * 24 * 60 * 60 * 1000).toISOString()
  const reruns = []
  t.mock.method(globalThis, 'fetch', async (url, opts) => {
    const {pathname, searchParams} = new URL(url)
    if (pathname.endsWith('/plain-issues.yml/runs')) {
      assert.equal(searchParams.get('branch'), 'main')
      assert.equal(searchParams.get('status'), 'failure')
      const event = searchParams.get('event')
      assert.ok(['issues', 'issue_comment'].includes(event))
      return Response.json({
        workflow_runs: [
          {id: event === 'issues' ? 42 : 43, updated_at: old, run_attempt: 1},
          {id: 44, updated_at: latest, run_attempt: 4},
        ],
      })
    }
    assert.equal(opts.method, 'POST')
    reruns.push(pathname)
    return new Response(null, {status: 201})
  })
  await recoverIntake()
  assert.deepEqual(
    reruns,
    [42, 43].map((n) => `/repos/depot/cli/actions/runs/${n}/rerun-failed-jobs`),
  )
})

for (const state of ['moved', 'archived', 'locked']) {
  test(`stops automatic publication when the target is ${state}`, async (t) => {
    const previous = process.env.ACTIONS_ID_TOKEN_REQUEST_URL
    process.env.ACTIONS_ID_TOKEN_REQUEST_URL = 'https://fixture.invalid/oidc'
    t.after(() => {
      if (previous === undefined) delete process.env.ACTIONS_ID_TOKEN_REQUEST_URL
      else process.env.ACTIONS_ID_TOKEN_REQUEST_URL = previous
    })
    const reports = []
    t.mock.method(globalThis, 'fetch', async (url, opts) => {
      const {pathname} = new URL(url)
      if (pathname === '/oidc') return Response.json({value: 'fixture'})
      if (pathname.endsWith('/' + id))
        return Response.json({issueID: issue.id, issueNumber: issue.number, body: 'Reply'})
      if (pathname.endsWith('/result')) {
        reports.push(JSON.parse(opts.body))
        return new Response(null, {status: 204})
      }
      if (pathname.endsWith('/depot/cli')) return Response.json({...repo, archived: state === 'archived'})
      if (pathname.endsWith('/issues/17')) {
        if (state === 'moved') {
          assert.equal(opts.redirect, 'manual')
          return new Response(null, {status: 301})
        }
        return Response.json({...issue, locked: state === 'locked'})
      }
      if (pathname.endsWith('/comments') && opts.method === 'GET') return Response.json([])
      assert.fail('Unexpected GitHub write')
    })
    await assert.rejects(deliver(id))
    assert.deepEqual(reports, [{status: 'failed', permanent: true}])
  })
}
