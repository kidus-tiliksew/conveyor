import { expect, type Page, type Route, test } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'

const at = (minute: number) => `2026-12-20T10:${String(minute).padStart(2, '0')}:00Z`

function storyContent(title: string) {
  return `# ${title}\n\nReaders need ${title.toLowerCase()}.\n\n\`\`\`conveyor:requirements\n- id: REQ-1\n  statement: A reader sees ${title.toLowerCase()}.\n  user_story:\n    as_a: reader\n    i_want: ${title.toLowerCase()}\n    so_that: the work is clear\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The page shows ${title.toLowerCase()}.\n\`\`\``
}

interface Version {
  requirement_id: string
  version: number
  content: string
  statements: unknown[]
  origin: string
  format: string
  parent_id?: string
  related_requirement_ids?: string[]
  legacy_replacements?: Record<string, unknown>[]
  confirmed: boolean
  retired: boolean
  workspace: string
  created_at: string
}

interface Document {
  requirement: Record<string, unknown> & { id: string; title: string; parent_id?: string; current_version?: number }
  versions: Version[]
}

interface Write {
  path: string
  body: Record<string, unknown> | null
  ifMatch?: string
}

// A mocked corpus that answers as the server does: a proposal changes no
// confirmed value, and an absent field keeps the confirmed one.
class Corpus {
  readonly documents = new Map<string, Document>()
  readonly writes: Write[] = []
  readonly reads: string[] = []
  refusal?: { status: number; body: string | object }
  role = 'operator'
  failList = false
  // While set, the list read waits for it.
  holdList?: Promise<void>
  // Runs after a proposal arrives and before the server stores it.
  beforeProposal?: () => void

  add(
    id: string,
    title: string,
    minute: number,
    options: Partial<Version> & {
      draft?: boolean
      archived?: boolean
      retired?: boolean
      missingFields?: boolean
    } = {},
  ) {
    const { draft = false, archived = false, missingFields = false, ...fields } = options
    const version: Version = {
      requirement_id: id,
      version: 1,
      content: storyContent(title),
      statements: [
        {
          id: 'REQ-1',
          statement: `A reader sees ${title.toLowerCase()}.`,
          user_story: { as_a: 'reader', i_want: title.toLowerCase(), so_that: 'the work is clear' },
          acceptance_criteria: [{ id: 'AC-1.1', statement: `The page shows ${title.toLowerCase()}.` }],
        },
      ],
      origin: 'operator',
      format: 'story',
      confirmed: !draft,
      retired: false,
      workspace: 'demo',
      created_at: at(minute),
      ...fields,
    }
    if (missingFields) Reflect.deleteProperty(version, 'format')
    this.documents.set(id, {
      requirement: {
        id,
        slug: id.slice(4),
        title,
        ...(draft ? {} : { current_version: 1 }),
        ...(draft || !fields.parent_id ? {} : { parent_id: fields.parent_id }),
        statement_high_water_mark: 1,
        archived,
        ...(archived ? { archived_by: 'user:usr_operator', archived_at: at(50) } : {}),
        workspace: 'demo',
        created_at: at(minute),
        updated_at: at(minute),
      },
      versions: [version],
    })
    return this
  }

  current(document: Document) {
    return document.versions.find((version) => version.version === document.requirement.current_version)
  }

  propose(id: string, body: Record<string, unknown>) {
    const document = this.documents.get(id) as Document
    const confirmed = this.current(document)
    const parent = 'parent_id' in body ? (body.parent_id as string) : confirmed?.parent_id
    const version: Version = {
      ...document.versions[document.versions.length - 1],
      version: document.versions.length + 1,
      content: String(body.content),
      format: String(body.format ?? confirmed?.format ?? 'legacy'),
      related_requirement_ids: (body.related_requirement_ids ?? confirmed?.related_requirement_ids) as string[],
      legacy_replacements: (body.legacy_replacements ??
        confirmed?.legacy_replacements) as Version['legacy_replacements'],
      confirmed: false,
      retired: false,
      created_at: at(55),
    }
    if (parent) version.parent_id = parent
    else Reflect.deleteProperty(version, 'parent_id')
    document.versions.push(version)
    return version
  }

  confirm(id: string, number: number) {
    const document = this.documents.get(id) as Document
    for (const version of document.versions) {
      if (version.version === number) version.confirmed = true
      else if (!version.confirmed && version.version < number) version.retired = true
    }
    const version = document.versions[number - 1]
    document.requirement = { ...document.requirement, current_version: number, parent_id: version.parent_id }
    return { requirement: document.requirement, version }
  }

  private pending(document: Document) {
    return document.versions.filter((version) => !version.confirmed && !version.retired)
  }

  private summary(document: Document) {
    const current = this.current(document)
    return {
      requirement: document.requirement,
      current_version: current && {
        requirement_id: current.requirement_id,
        version: current.version,
        origin: current.origin,
        confirmed: true,
        created_at: current.created_at,
        format: current.format,
        related_requirement_ids: current.related_requirement_ids,
      },
      pending_version_count: this.pending(document).length,
      serving_tasks: [],
      staleness: { delivery_after_intent: false, partial_evaluation: false, deliveries: [], active_drift: [] },
      confirmation_eligible: true,
    }
  }

  private async answer(route: Route) {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo', config_version: 1 }] })
    if (path === '/v1/me')
      return route.fulfill({ json: callerIdentity({ id: 'usr_reader', role: this.role }, request) })
    if (path === '/v1/workspace') return route.fulfill({ json: { workspace: 'demo', repos: ['conveyor'] } })
    if (path === '/v1/next-actions') return route.fulfill({ json: this.inbox() })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    if (request.method() === 'POST') {
      const body = request.postDataJSON() as Record<string, unknown> | null
      this.writes.push({ path, body, ifMatch: request.headers()['if-match'] })
      const refusal = this.refusal
      if (refusal)
        return typeof refusal.body === 'string'
          ? route.fulfill({ status: refusal.status, contentType: 'text/plain', body: refusal.body })
          : route.fulfill({ status: refusal.status, json: refusal.body })
      if (path === '/v1/requirements' && body) {
        this.add(String(body.id), String(body.title), 56, {
          draft: true,
          content: String(body.content),
          parent_id: body.parent_id as string | undefined,
        })
        const created = this.documents.get(String(body.id)) as Document
        return route.fulfill({ status: 201, json: { requirement: created.requirement, version: created.versions[0] } })
      }
      const [, id, number, act] =
        /^\/v1\/requirements\/([^/]+)\/versions(?:\/(\d+)\/(confirm|dismiss))?$/.exec(path) ?? []
      if (act === 'confirm') return route.fulfill({ json: this.confirm(id, Number(number)) })
      if (act === 'dismiss') {
        const version = this.documents.get(id)?.versions[Number(number) - 1] as Version
        version.retired = true
        return route.fulfill({ json: version })
      }
      if (id && body) this.beforeProposal?.()
      if (id && body) return route.fulfill({ status: 201, json: this.propose(id, body) })
    }
    this.reads.push(path)
    if (path === '/v1/requirements') await this.holdList
    if (path === '/v1/requirements' && this.failList)
      return route.fulfill({ status: 503, json: { message: 'The document store is busy.' } })
    if (path === '/v1/requirements')
      return route.fulfill({ json: [...this.documents.values()].map((document) => this.summary(document)) })
    const [, id, part] = /^\/v1\/requirements\/([^/]+)(?:\/(versions|events))?$/.exec(path) ?? []
    const document = this.documents.get(id)
    if (part === 'events')
      return route.fulfill({ json: { events: [], total: 0, limit: 50, offset: 0, snapshot_id: 0 } })
    if (document && part === 'versions') return route.fulfill({ json: document.versions })
    if (document)
      return route.fulfill({
        json: {
          ...this.summary(document),
          current_version: this.current(document),
          pending_versions: this.pending(document),
          serving_blueprints: [],
          planning_sessions: [],
          artifacts: [],
          migrated_seed: false,
        },
      })
    return route.fulfill({ json: [] })
  }

  private inbox() {
    const items = [...this.documents.values()].flatMap((document) =>
      this.pending(document).map((version) => ({
        band: 'decisions',
        kind: 'document_proposal',
        label: 'Requirement proposal',
        proposal: {
          id: document.requirement.id,
          title: document.requirement.title,
          tier: 'requirement',
          version: version.version,
          origin_type: 'operator',
          proposed_at: version.created_at,
        },
      })),
    )
    return { items, total: items.length, limit: 100, offset: 0, operator_decisions: items.length }
  }

  async open(page: Page, address: string) {
    await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
    await page.route('**/v1/**', (route) => this.answer(route))
    await page.goto(`/w/demo/${address}`)
  }

  get confirms() {
    return this.writes.filter((write) => write.path.endsWith('/confirm'))
  }
}

// Two trees, the first with three levels, and one item of each special kind.
function nestedCorpus() {
  return new Corpus()
    .add('req-delivery', 'Delivery', 10)
    .add('req-review', 'Review', 11, { parent_id: 'req-delivery', related_requirement_ids: ['req-alerts'] })
    .add('req-merge', 'Merge', 12, { parent_id: 'req-delivery' })
    .add('req-seats', 'Review seats', 13, { parent_id: 'req-review' })
    .add('req-people', 'People', 14)
    .add('req-alerts', 'Alerts', 15, { parent_id: 'req-people' })
    .add('req-old', 'Old list', 16, { missingFields: true })
    .add('req-draft', 'Draft idea', 17, { draft: true, parent_id: 'req-people' })
    .add('req-retired', 'Retired area', 18, { archived: true })
    .add('req-orphan', 'Orphan', 19, { parent_id: 'req-retired' })
}

const navigation = (page: Page) => page.getByRole('navigation', { name: 'Document tree' })
const canvas = (page: Page) => page.getByRole('region', { name: 'Requirement document' })
const links = (page: Page) => page.getByRole('region', { name: 'Place in the tree' })
const beside = (page: Page) => page.getByRole('region', { name: 'Changes beside the text' })

// Each visible title, indented by the number of lists around it. One call reads
// the whole tree, so a render between two reads cannot mix two trees.
function outline(page: Page) {
  return page.evaluate(() =>
    [...document.querySelectorAll('[data-requirement-tree] [data-requirement-title]')].map((row) => {
      let depth = -1
      for (let list = row.closest('ul'); list; list = list.parentElement?.closest('ul') ?? null) depth++
      return `${'  '.repeat(depth)}${row.querySelector('.truncate')?.textContent}`
    }),
  )
}

const expectOutline = (page: Page, rows: readonly string[]) => expect.poll(() => outline(page)).toEqual(rows)

async function sortByName(page: Page) {
  await navigation(page).getByRole('button', { name: 'Sort requirements by' }).click()
  await page.getByRole('menuitemradio', { name: 'Name' }).click()
}

const byName = [
  'Delivery',
  '  Merge',
  '  Review',
  '    Review seats',
  'Draft idea',
  'Old list',
  'Orphan',
  'People',
  '  Alerts',
]

test('the tree nests requirements, keeps search context, and opens the path to a link', async ({ page }) => {
  const corpus = nestedCorpus()
  corpus.propose('req-merge', { content: storyContent('Merge soon') })
  await corpus.open(page, 'requirements?requirement=req-seats')
  const tree = navigation(page)
  await expect(tree.getByRole('button', { name: 'Review seats' })).toHaveAttribute('aria-current', 'true')

  await test.step('siblings sort inside their parent', async () => {
    await expectOutline(page, [
      'Orphan',
      'Draft idea',
      'Old list',
      'People',
      '  Alerts',
      'Delivery',
      '  Merge',
      '  Review',
      '    Review seats',
    ])
    await sortByName(page)
    await expectOutline(page, byName)
    await expect(tree.getByRole('button', { name: /Draft idea/ })).toContainText('not yet confirmed')
    await expect(tree.getByRole('button', { name: /^Merge/ }).getByLabel('1 attention item')).toBeVisible()
    await expect(tree.getByRole('button', { name: /^Delivery/ }).getByLabel(/attention/)).toHaveCount(0)
  })

  await test.step('a search keeps the path above each match', async () => {
    const search = tree.getByRole('searchbox', { name: 'Search requirements' })
    await search.fill('seats')
    await expectOutline(page, ['Delivery', '  Review', '    Review seats'])
    await search.fill('nothing')
    await expect(tree.getByText('No requirements match your search.')).toBeVisible()
    await search.fill('')
  })

  await test.step('the keyboard closes a branch, and a link opens it again', async () => {
    await tree.getByRole('button', { name: 'Review seats' }).focus()
    await page.keyboard.press('ArrowLeft')
    await expect(tree.getByRole('button', { name: 'Review', exact: true })).toBeFocused()
    await page.keyboard.press('ArrowLeft')
    await page.keyboard.press('ArrowLeft')
    await expect(tree.getByRole('button', { name: 'Delivery', exact: true })).toBeFocused()
    await page.keyboard.press('ArrowLeft')
    await expect(tree.getByRole('button', { name: 'Expand Delivery' })).toHaveAttribute('aria-expanded', 'false')
    await expectOutline(
      page,
      byName.filter((row) => !/Merge|Review/.test(row)),
    )
    await page.keyboard.press('ArrowDown')
    await expect(tree.getByRole('button', { name: /Draft idea/ })).toBeFocused()
    await tree.getByRole('button', { name: /^Alerts/ }).click()
    await expect(canvas(page).getByRole('heading', { name: 'Alerts', level: 2 })).toBeVisible()
    await page.goBack()
    await page.goto('/w/demo/requirements?requirement=req-review')
    await expect(tree.getByRole('button', { name: 'Review', exact: true })).toHaveAttribute('aria-current', 'true')
  })

  await test.step('the page names parent, children, and related requirements apart', async () => {
    await expect(links(page)).toHaveText(/ParentDelivery.*Current childrenReview seats.*Related requirementsAlerts/)
    await links(page).getByRole('link', { name: 'Alerts' }).click()
    await expect(page).toHaveURL(/requirement=req-alerts$/)
    await expect(links(page)).toHaveText('ParentPeople')
  })

  await test.step('archived links and exact versions still open', async () => {
    await page.goto('/w/demo/requirements?requirement=req-orphan')
    await expect(links(page)).toContainText('Retired area (archived)')
    await links(page).getByRole('link', { name: 'Retired area' }).click()
    await expect(canvas(page).getByText('This requirement is archived.')).toBeVisible()
    for (const name of ['Edit', 'Move', 'Add child'])
      await expect(canvas(page).getByRole('button', { name, exact: true })).toHaveCount(0)
    await page.goto('/w/demo/requirements?requirement=req-merge&target=2')
    await expect(canvas(page).getByText('Readers need merge soon.')).toBeVisible()
    await expect(page).toHaveURL(/target=2/)
    await expect(canvas(page).getByRole('button', { name: 'Edit', exact: true })).toHaveCount(0)
    await page.goto('/w/demo/requirements?requirement=req-merge&target=9')
    await expect(canvas(page).getByText('The selected version is unavailable for this document.')).toBeVisible()
  })
  expect(corpus.writes).toEqual([])
})

test('a person proposes the first requirement and a child, and the server decides', async ({ page }) => {
  const corpus = new Corpus()
  await corpus.open(page, 'requirements')
  await expect(page.getByRole('heading', { name: 'Nothing written down yet' })).toBeVisible()
  await canvas(page).getByRole('button', { name: 'Create requirement' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create requirement' })
  const text = dialog.getByLabel('Text')
  const send = dialog.getByRole('button', { name: 'Propose requirement' })
  await dialog.getByLabel('Title').fill('Fast search')
  await expect(dialog.getByLabel('Permanent ID')).toHaveValue('req-fast-search')
  await expect(text).toHaveValue(/^# Fast search\n[\s\S]*user_story:[\s\S]*id: AC-1\.1/)

  for (const refusal of [
    'requirement content: REQ-1 user_story requires as_a, i_want, and so_that',
    'a story requirement needs at least one acceptance criterion on REQ-1',
  ])
    await test.step(refusal, async () => {
      corpus.refusal = { status: 400, body: refusal }
      await send.click()
      await expect(dialog.getByRole('alert')).toHaveText(refusal)
      await expect(dialog.getByLabel('Title')).toHaveValue('Fast search')
    })

  corpus.refusal = undefined
  corpus.writes.length = 0
  await text.fill(storyContent('Fast search'))
  // Two clicks in one task reach the form before it can disable its button.
  await send.evaluate((button: HTMLButtonElement) => {
    button.click()
    button.click()
  })
  await expect(dialog).toHaveCount(0)
  expect(corpus.writes).toEqual([
    {
      path: '/v1/requirements',
      ifMatch: undefined,
      body: {
        id: 'req-fast-search',
        title: 'Fast search',
        content: storyContent('Fast search'),
        format: 'story',
        origin: 'operator',
      },
    },
  ])
  await expect(page).toHaveURL(/\?requirement=req-fast-search&(?=.*tab=changes)(?=.*target=1)/)
  await expect(navigation(page).getByRole('button', { name: /Fast search/ })).toContainText('not yet confirmed')

  await canvas(page).getByRole('button', { name: 'Confirm version 1' }).click()
  await expect
    .poll(() => corpus.confirms)
    .toEqual([{ path: '/v1/requirements/req-fast-search/versions/1/confirm', body: null, ifMatch: '"0"' }])
  await page.getByRole('tab', { name: 'document', exact: true }).click()
  await canvas(page).getByRole('button', { name: 'Add child' }).click()
  await expect(dialog.getByLabel('Parent')).toHaveValue('req-fast-search')
  await dialog.getByLabel('Title').fill('Saved filters')
  await text.fill(storyContent('Saved filters'))
  await send.click()
  await expect(dialog).toHaveCount(0)
  expect(corpus.writes.at(-1)?.body).toMatchObject({ id: 'req-saved-filters', parent_id: 'req-fast-search' })
  await expect(beside(page)).toHaveText('ParentFast search')
  // The draft keeps its place at the top until a person confirms it.
  await expectOutline(page, ['Fast search', 'Saved filters'])
  expect(corpus.confirms).toHaveLength(1)
})

test('an edit starts from the confirmed text and stops when that text changed', async ({ page }) => {
  const corpus = nestedCorpus()
  await corpus.open(page, 'requirements?requirement=req-review')
  await canvas(page).getByRole('button', { name: 'Edit', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Edit Review' })
  const send = dialog.getByRole('button', { name: 'Propose edit' })
  await expect(dialog.getByLabel('Text')).toHaveValue(storyContent('Review'))
  await expect(send).toBeDisabled()
  const edited = storyContent('Review').replace('Readers need review.', 'Readers need a second look.')
  await dialog.getByLabel('Text').fill(edited)

  const document = corpus.documents.get('req-review') as Document
  document.requirement.current_version = 7
  document.versions[0].version = 7
  await send.click()
  await expect(dialog.getByRole('alert')).toContainText('This requirement changed after you opened this form')
  await expect(dialog.getByLabel('Text')).toHaveValue(edited)
  expect(corpus.writes).toEqual([])

  document.requirement.current_version = 1
  document.versions[0].version = 1
  await send.click()
  await expect(dialog).toHaveCount(0)
  // Absent fields keep the confirmed parent, links and format.
  expect(corpus.writes).toEqual([
    {
      path: '/v1/requirements/req-review/versions',
      ifMatch: undefined,
      body: { content: edited, origin: 'operator' },
    },
  ])
  await expect(page.getByRole('heading', { name: 'Review version 2' })).toBeVisible()
  await expect(beside(page)).toHaveCount(0)
})

test('a move shows both parents and changes the tree only after a person confirms it', async ({ page }) => {
  const corpus = nestedCorpus()
  await corpus.open(page, 'requirements?requirement=req-review')
  await sortByName(page)
  const dialog = page.getByRole('dialog', { name: 'Move Review' })
  const attention = page.getByRole('region', { name: 'Needs your attention' })
  const move = async (parent: string) => {
    await canvas(page).getByRole('button', { name: 'Move', exact: true }).click()
    await dialog.getByLabel('New parent').selectOption(parent)
    await dialog.getByRole('button', { name: 'Propose move' }).click()
  }

  await test.step('the form offers only parents that can work', async () => {
    await canvas(page).getByRole('button', { name: 'Move', exact: true }).click()
    await expect(dialog.getByText('Current parent: Delivery')).toBeVisible()
    await expect(dialog.getByLabel('New parent').locator('option')).toHaveText([
      'Choose a new parent',
      'Top level',
      'Alerts · req-alerts',
      'Merge · req-merge',
      'Old list · req-old',
      'Orphan · req-orphan',
      'People · req-people',
    ])
    await expect(dialog.getByRole('button', { name: 'Propose move' })).toBeDisabled()
    await dialog.getByRole('button', { name: 'Cancel' }).click()
  })

  await test.step('a refused loop stays visible', async () => {
    const refusal = 'requirement req-review cannot have parent req-people because the link makes a cycle'
    corpus.refusal = { status: 400, body: refusal }
    await move('req-people')
    await expect(dialog.getByRole('alert')).toHaveText(refusal)
    await dialog.getByRole('button', { name: 'Cancel' }).click()
    corpus.refusal = undefined
    corpus.writes.length = 0
  })

  await test.step('a dismissed move changes nothing', async () => {
    await move('req-people')
    await expect(beside(page)).toHaveText('Parent beforeDeliveryParent afterPeople')
    await attention.getByRole('button', { name: 'Dismiss' }).click()
    await page
      .getByRole('dialog')
      .getByRole('button', { name: /^Dismiss/ })
      .click()
    await expect(attention.getByRole('button', { name: /Confirm version/ })).toHaveCount(0)
    await expectOutline(page, byName)
    await page.goto('/w/demo/requirements?requirement=req-review')
    await sortByName(page)
  })

  let tree: readonly string[] = byName
  for (const [parent, title, version, expected] of [
    [
      'req-people',
      'People',
      3,
      ['Delivery', '  Merge', 'Draft idea', 'Old list', 'Orphan', 'People', '  Alerts', '  Review', '    Review seats'],
    ],
    [
      '',
      'Top level',
      4,
      ['Delivery', '  Merge', 'Draft idea', 'Old list', 'Orphan', 'People', '  Alerts', 'Review', '  Review seats'],
    ],
  ] as const)
    await test.step(`a confirmed move to ${title}`, async () => {
      await expectOutline(page, tree)
      const old = structuredClone(corpus.current(corpus.documents.get('req-review') as Document) as Version)
      corpus.writes.length = 0
      await move(parent)
      await expect(page.getByRole('heading', { name: `Review version ${version}` })).toBeVisible()
      await expect(beside(page)).toContainText(`Parent after${title}`)
      await expect(attention).toContainText(`to ${title}.`)
      await expect(canvas(page).getByText('The text is the same in both versions.')).toBeVisible()
      expect(corpus.writes).toEqual([
        {
          path: '/v1/requirements/req-review/versions',
          ifMatch: undefined,
          body: { content: old.content, origin: 'operator', parent_id: parent },
        },
      ])
      await expectOutline(page, tree)
      await attention.getByRole('button', { name: `Confirm version ${version}` }).click()
      await expectOutline(page, expected)
      tree = expected
      expect(corpus.confirms).toEqual([
        {
          path: `/v1/requirements/req-review/versions/${version}/confirm`,
          body: null,
          ifMatch: `"${old.version}"`,
        },
      ])
      const now = corpus.current(corpus.documents.get('req-review') as Document) as Version
      expect([now.requirement_id, now.content, now.statements, now.related_requirement_ids]).toEqual([
        old.requirement_id,
        old.content,
        old.statements,
        old.related_requirement_ids,
      ])
      await page.getByRole('tab', { name: 'document', exact: true }).click()
      await page.goto('/w/demo/requirements?requirement=req-review')
      await sortByName(page)
    })
})

test('a form ends with its page, and a late confirm by another person stays visible', async ({ page }) => {
  const corpus = nestedCorpus()
  await corpus.open(page, 'requirements?requirement=req-alerts')
  await links(page).getByRole('link', { name: 'People' }).click()
  await expect(canvas(page).getByRole('heading', { name: 'People', level: 2 })).toBeVisible()
  await canvas(page).getByRole('button', { name: 'Edit', exact: true }).click()
  await expect(page.getByRole('dialog', { name: 'Edit People' })).toBeVisible()
  await page.goBack()
  await expect(canvas(page).getByRole('heading', { name: 'Alerts', level: 2 })).toBeVisible()
  await page.goForward()
  await expect(canvas(page).getByRole('heading', { name: 'People', level: 2 })).toBeVisible()
  await expect(page.getByRole('dialog')).toHaveCount(0)

  // Another person confirms new text after this move passed its last check.
  corpus.beforeProposal = () => {
    corpus.propose('req-people', { content: storyContent('People').replace('Readers need', 'All readers need') })
    corpus.confirm('req-people', 2)
  }
  await canvas(page).getByRole('button', { name: 'Move', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Move People' })
  await dialog.getByLabel('New parent').selectOption('req-delivery')
  await dialog.getByRole('button', { name: 'Propose move' }).click()
  await expect(page.getByRole('heading', { name: 'Review version 3' })).toBeVisible()
  await expect(page.getByLabel('Base version')).toHaveValue('2')
  await expect(beside(page)).toHaveText('Parent beforeTop levelParent afterDelivery')
  await expect(page.getByRole('region', { name: 'Version comparison' })).toContainText('1 changed section')
  expect(corpus.confirms).toEqual([])
})

test('a form sends the parent it shows, also while the list loads or loses that parent', async ({ page }) => {
  const corpus = nestedCorpus()
  let release = () => {}
  corpus.holdList = new Promise((resolve) => {
    release = resolve
  })
  // The page opens from its own read, before the list that holds the parents.
  await corpus.open(page, 'requirements?requirement=req-people')
  await canvas(page).getByRole('button', { name: 'Add child' }).click()
  const create = page.getByRole('dialog', { name: 'Create requirement' })
  const shown = (label: string) => page.getByRole('dialog').getByLabel(label).locator('option:checked')
  const send = create.getByRole('button', { name: 'Propose requirement' })
  await create.getByLabel('Title').fill('Contacts')
  await create.getByLabel('Text').fill(storyContent('Contacts'))
  await expect(shown('Parent')).toHaveText('req-people (loading…)')
  await expect(send).toBeDisabled()
  release()
  await expect(shown('Parent')).toHaveText('People · req-people')
  await send.click()
  await expect(create).toHaveCount(0)
  expect(corpus.writes.map((write) => write.body?.parent_id)).toEqual(['req-people'])

  await page.goto('/w/demo/requirements?requirement=req-review')
  await canvas(page).getByRole('button', { name: 'Move', exact: true }).click()
  const move = page.getByRole('dialog', { name: 'Move Review' })
  const sendMove = move.getByRole('button', { name: 'Propose move' })
  await move.getByLabel('New parent').selectOption('req-people')
  // The page reads the list again after a refusal, and the parent is archived.
  const people = corpus.documents.get('req-people') as Document
  people.requirement.archived = true
  corpus.refusal = { status: 400, body: 'that requirement is archived' }
  await sendMove.click()
  await expect(shown('New parent')).toHaveText('People · req-people (unavailable)')
  await expect(move.getByRole('status')).toHaveText('This parent is no longer available. Choose another one.')
  await expect(sendMove).toBeDisabled()
  corpus.refusal = undefined
  corpus.writes.length = 0
  await move.getByLabel('New parent').selectOption('req-merge')
  await expect(shown('New parent')).toHaveText('Merge · req-merge')
  await sendMove.click()
  await expect(move).toHaveCount(0)
  expect(corpus.writes.map((write) => write.body?.parent_id)).toEqual(['req-merge'])
})

test('a new requirement stays open when the list does not load again', async ({ page }) => {
  const corpus = nestedCorpus()
  await corpus.open(page, 'requirements?requirement=req-people')
  await canvas(page).getByRole('button', { name: 'Add child' }).click()
  const dialog = page.getByRole('dialog', { name: 'Create requirement' })
  await dialog.getByLabel('Title').fill('Contacts')
  await dialog.getByLabel('Text').fill(storyContent('Contacts'))
  await expect(dialog.getByLabel('Parent')).toHaveValue('req-people')
  corpus.failList = true
  await dialog.getByRole('button', { name: 'Propose requirement' }).click()
  await expect(dialog).toHaveCount(0, { timeout: 20_000 })
  await expect(page.getByRole('heading', { name: 'Review version 1' })).toBeVisible()
  await expect(canvas(page).getByText('The document store is busy.')).toBeVisible()
  await expect(page).toHaveURL(/requirement=req-contacts&(?=.*tab=changes)(?=.*target=1)/)
  // Another choice still works, and the page does not come back by itself.
  await navigation(page).getByRole('button', { name: 'Alerts' }).click()
  await expect(canvas(page).getByRole('heading', { name: 'Alerts', level: 2 })).toBeVisible()
})

test('Revise keeps a proposed move and never sends it again after a failed confirm', async ({ page }) => {
  const corpus = nestedCorpus()
  const replacements = [{ source_id: 'REQ-1', target_requirement_id: 'req-review' }]
  corpus.propose('req-review', {
    content: storyContent('Review'),
    parent_id: '',
    related_requirement_ids: [],
    legacy_replacements: replacements,
  })
  await corpus.open(page, 'requirements?requirement=req-review&tab=changes&target=2&base=1')
  await expect(beside(page)).toHaveText('Parent beforeDeliveryParent afterTop levelRelated, removedAlerts')
  await canvas(page).getByRole('button', { name: 'Revise', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Revise version 2 of Review' })
  await expect(dialog.getByRole('region', { name: 'Changes beside the text' })).toContainText('Parent afterTop level')
  const revised = `${storyContent('Review')}\n`
  await dialog.getByLabel('Proposal content').fill(revised)
  await page.route('**/versions/3/confirm*', (route) => {
    corpus.writes.push({ path: 'confirm 3', body: null })
    return route.fulfill({ status: 409, json: { error: 'requirement_current_version_mismatch' } })
  })
  await dialog.getByRole('button', { name: 'Propose and confirm' }).click()
  await expect(dialog.getByRole('alert')).toContainText('Version 3 was proposed, but confirmation failed.')
  await expect(dialog.getByRole('button', { name: 'Propose and confirm' })).toBeDisabled()
  expect(corpus.writes.map((write) => write.body)).toEqual([
    {
      content: revised,
      origin: 'operator',
      parent_id: '',
      format: 'story',
      related_requirement_ids: [],
      legacy_replacements: replacements,
    },
    null,
  ])
  await dialog.getByRole('button', { name: 'Close' }).click()
  await expect(canvas(page).getByRole('button', { name: 'Review changes · v3' })).toBeVisible()
})

test('each role sees only the acts it can use, and the Inbox names a proposed move', async ({ context }) => {
  for (const row of [
    { role: 'viewer', proposes: 0, confirms: 0 },
    { role: 'contributor', proposes: 1, confirms: 0 },
    { role: 'operator', proposes: 1, confirms: 1 },
  ])
    await test.step(row.role, async () => {
      const page = await context.newPage()
      const corpus = nestedCorpus()
      corpus.role = row.role
      corpus.propose('req-review', { content: storyContent('Review'), parent_id: 'req-people' })
      await corpus.open(page, 'requirements?requirement=req-review')
      await expect(canvas(page).getByRole('heading', { name: 'Review', level: 2 })).toBeVisible()
      await expect(links(page)).toContainText('Delivery')
      await expect(canvas(page).getByText('Moves this requirement from')).toContainText('from Delivery to People.')
      for (const name of ['Edit', 'Move', 'Add child'])
        await expect(canvas(page).getByRole('button', { name, exact: true })).toHaveCount(row.proposes)
      await expect(page.getByRole('button', { name: 'Create requirement' })).toHaveCount(row.proposes)
      for (const name of ['Confirm version 2', 'Dismiss'])
        await expect(canvas(page).getByRole('button', { name, exact: true })).toHaveCount(row.confirms)
      if (row.confirms) {
        await page.goto('/w/demo/inbox')
        const changes = page.getByRole('region', { name: 'Proposed changes' }).first()
        await expect(changes).toContainText('Parent beforeDeliveryParent afterPeople')
        await expect(changes).toContainText('The text is the same in both versions.')
      }
      await page.close()
    })
})

// The visual record for the pull request. The Playwright report carries each
// image, and the directory named by CONVEYOR_SCREENSHOT_DIR keeps a local copy.
test('requirement tree screenshots at 375 px and 1280 px', async ({ context }, testInfo) => {
  test.slow()
  const shots = process.env.CONVEYOR_SCREENSHOT_DIR
  for (const width of [375, 1280])
    await test.step(`${width} px`, async () => {
      const page = await context.newPage()
      await page.setViewportSize({ width, height: 900 })
      const shot = async (name: string) => {
        await page.evaluate(() => document.fonts.ready)
        expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0)
        const file = `requirement-${name}-${width}.png`
        const body = await page.screenshot({ path: shots ? `${shots}/${file}` : undefined, animations: 'disabled' })
        await testInfo.attach(file, { body, contentType: 'image/png' })
      }
      const corpus = nestedCorpus()
      await corpus.open(page, 'requirements?requirement=req-review')
      await expect(links(page)).toContainText('Alerts')
      await shot('page')
      if (width === 375) {
        await page.getByRole('button', { name: 'Documents' }).click()
        await expect(navigation(page).getByRole('button', { name: 'Review seats' })).toBeVisible()
        await shot('tree')
        await page.getByRole('button', { name: 'Close document list' }).click()
      }
      for (const [button, name] of [
        ['Edit', 'edit'],
        ['Add child', 'create'],
        ['Move', 'move'],
      ]) {
        await canvas(page).getByRole('button', { name: button, exact: true }).click()
        await shot(name)
        if (name !== 'move') await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
      }
      await page.getByRole('dialog').getByLabel('New parent').selectOption('')
      await page.getByRole('dialog').getByRole('button', { name: 'Propose move' }).click()
      await expect(beside(page)).toBeVisible()
      await shot('review')
      await canvas(page).getByRole('button', { name: 'Revise', exact: true }).click()
      await expect(page.getByRole('dialog').getByLabel('Proposal content')).toBeVisible()
      await shot('revise')
      await page.goto('/w/demo/inbox')
      if (width === 375) await page.getByText('Review', { exact: true }).first().click()
      await expect(page.getByRole('region', { name: 'Proposed changes' }).first()).toBeVisible()
      await shot('inbox')
      await page.close()
    })
})
