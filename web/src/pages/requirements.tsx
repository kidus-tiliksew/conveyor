import { type UseQueryResult, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useSearch } from '@tanstack/react-router'
import {
  Archive,
  ArrowRight,
  Check,
  Clock,
  Download,
  ExternalLink,
  FileText,
  FileUp,
  History,
  ListChecks,
  Paperclip,
  Plus,
  RotateCcw,
  Sparkles,
  Trash2,
  X,
} from 'lucide-react'
import { type ReactNode, type RefObject, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useWorkspaceCapability, useWorkspaceSelection } from '../components/app-shell'
import { ArchiveDocumentDialog, type SuccessorCandidate } from '../components/documents/archive-document-dialog'
import { type AttentionItem, AttentionSurface } from '../components/documents/attention-surface'
import { DocumentEventsStatus, MoreDocumentEvents, useDocumentEvents } from '../components/documents/document-events'
import {
  archivedByDismissal,
  changesTargetVersion,
  DocumentReview,
  dismissalArchiveConsequence,
  dismissalArchiveDescription,
  type ReviewSearch,
  reviewVersionLabel,
  selectedReviewVersion,
} from '../components/documents/document-review'
import { documentMatchesQuery } from '../components/documents/document-search'
import { compareDocuments, type DocumentSort, type DocumentSortDirection } from '../components/documents/document-sort'
import {
  DocumentTree,
  DocumentTreeGroup,
  DocumentTreeItem,
  DocumentTreeNote,
  DocumentTreeToolbar,
} from '../components/documents/document-tree'
import { DriftResolutionForm } from '../components/documents/drift-resolution-form'
import { RequirementEditImpactPreview } from '../components/documents/requirement-edit-impact'
import {
  ParentReference,
  parentChanged,
  placementChanged,
  RequirementLinks,
  RequirementPlacementChange,
  requirementListQuery,
} from '../components/documents/requirement-placement'
import {
  type RequirementProposal,
  RequirementProposalDialog,
} from '../components/documents/requirement-proposal-dialog'
import {
  buildRequirementTree,
  RequirementTree,
  requirementAncestors,
  searchRequirementTree,
} from '../components/documents/requirement-tree'
import { pendingSizeWarnings, SizeNote } from '../components/documents/size-note'
import { SuccessorLinks } from '../components/documents/successor-links'
import {
  confirmTriggerKey,
  useVersionConfirm,
  type VersionConfirm,
  VersionConfirmNotice,
} from '../components/documents/version-confirm-dialog'
import { VersionDiff } from '../components/documents/version-diff'
import { VersionDismissDialog } from '../components/documents/version-dismiss-dialog'
import { VersionReviseDialog } from '../components/documents/version-revise-dialog'
import { LineageExplorer } from '../components/lineage/lineage-explorer'
import { Badge } from '../components/ui/badge'
import { Button } from '../components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../components/ui/card'
import { Dialog } from '../components/ui/dialog'
import { Disclosure } from '../components/ui/disclosure'
import { MarkdownProse, withoutLeadingTitle } from '../components/ui/markdown-prose'
import { PageHeader } from '../components/ui/page-header'
import { ResumeInterviews } from '../components/workspace/start/resume-list'
import {
  acknowledgeRequirementStaleness,
  archiveRequirement,
  createRequirementStalenessFollowUp,
  deleteReferenceDocument,
  dismissRequirementVersion,
  downloadArtifact,
  fetchCheckpointContextCandidates,
  fetchReferenceDocuments,
  fetchReferenceDocumentVersions,
  fetchRequirement,
  fetchRequirementVersions,
  fetchSystemDesigns,
  restoreRequirement,
  updateTaskContext,
  uploadArtifact,
  uploadReferenceDocument,
} from '../lib/api'
import { sessionGoalLabel, taskStateLabels } from '../lib/contracts'
import { errorMessage } from '../lib/errors'
import { taskDetailQueryKey } from '../lib/query-keys'
import type {
  CheckpointContextCandidate,
  ReferenceDocument,
  ReferenceDocumentVersion,
  RequirementDerivation,
  RequirementSummary,
  RequirementVersion,
  RequirementView,
  SystemDesignSummary,
  TaskEvent,
} from '../lib/types'

const originLabels: Record<RequirementVersion['origin'], string> = {
  chat: 'Written in a planning conversation',
  drift_amendment: 'Written from a delivery change',
  feature_migration: 'Carried over from the old feature list',
  operator: 'Written by an operator',
  implementation: 'Proposed by an implementation task',
}

// The page and the requirement canvas share one list of overviews, deleted ones
// included. One definition keeps either of them from storing a shorter list
// under the key that the other reads.
function referenceDocumentsQuery(workspace: string) {
  return {
    queryKey: ['reference-documents', workspace],
    queryFn: () => fetchReferenceDocuments(workspace),
    enabled: Boolean(workspace),
  }
}

const referenceAnchor = /^reference-(.+)-v(\d+)$/

export function visibleRequirements(
  requirements: RequirementSummary[],
  query: string,
  sort: DocumentSort,
  direction: DocumentSortDirection,
) {
  return requirements
    .filter((item) => documentMatchesQuery(item.requirement, query))
    .sort((left, right) => compareDocuments(left.requirement, right.requirement, sort, direction))
}

function requirementAttentionCount(item: RequirementSummary) {
  const countableDrift = new Set(
    (item.staleness?.active_drift ?? [])
      .filter((drift) => drift.requirement_id === item.requirement.id)
      .map((drift) => drift.id),
  ).size
  return (
    item.pending_version_count +
    Number(Boolean(item.staleness?.delivery_after_intent)) +
    Number(Boolean(item.staleness?.partial_evaluation)) +
    countableDrift
  )
}

/**
 * Requirements is a document tree beside a document canvas. The tree groups
 * the product overviews apart from
 * the requirement corpus; whichever document is selected becomes the canvas,
 * with shared Changes and History views (component-web-document-surfaces). Machinery signals
 * and actions remain in the canvas attention surface; the tree may carry the
 * compact aggregate approved for the Requirements list. The
 * assistant column is withdrawn while in-product planning is parked — nothing
 * about propose→confirm changes: revisions still
 * arrive as proposed versions an operator confirms here.
 */
export function RequirementsPage() {
  const canManageReferenceDocuments = useWorkspaceCapability('manage_reference_documents')
  const { workspace } = useWorkspaceSelection()
  const navigate = useNavigate()
  const client = useQueryClient()
  const search = useSearch({ from: '/w/$workspaceId/requirements' })
  const { data: requirements, isLoading, error } = useQuery(requirementListQuery(workspace))
  const canPropose = useWorkspaceCapability('propose_documents')
  const selectedId = search.requirement ?? ''

  // Overviews open on the same canvas as requirements. Their selection lives
  // in the existing `#reference-<id>-v<n>` anchor rather than a new query key,
  // so the links proposals already carry keep working unchanged.
  const [openOverview, setOpenOverview] = useState<{ id: string; version?: number } | undefined>(() =>
    readOverviewAnchor(window.location.hash),
  )
  // The page owns the selected requirement's detail query, so the detail
  // request starts beside the list request instead of after it. The canvas
  // reads this query result and starts no request of its own
  // (component-web-document-surfaces).
  const detail = useQuery({
    ...requirementDetailQuery(workspace, selectedId),
    enabled: Boolean(workspace && selectedId && !openOverview),
  })
  const overviewList = useQuery(referenceDocumentsQuery(workspace))
  const { data: overviews = [], isSuccess: overviewsLoaded } = overviewList
  const liveOverviews = overviews.filter((document) => !document.deleted)
  const deletedOverviews = overviews.filter((document) => document.deleted)
  const [query, setQuery] = useState('')
  const [sort, setSort] = useState<DocumentSort>('updated')
  const [direction, setDirection] = useState<DocumentSortDirection>('descending')
  const liveRequirements = useMemo(
    () => (requirements ?? []).filter((item) => !item.requirement.archived),
    [requirements],
  )
  const archivedRequirements = useMemo(
    () => (requirements ?? []).filter((item) => item.requirement.archived),
    [requirements],
  )
  const tree = useMemo(
    () => buildRequirementTree(visibleRequirements(liveRequirements, '', sort, direction)),
    [direction, liveRequirements, sort],
  )
  const visible = useMemo(() => searchRequirementTree(tree, query), [query, tree])
  // The page holds the closed branches, because the narrow drawer drops its
  // content each time it closes.
  const [collapsed, setCollapsed] = useState<ReadonlySet<string>>(new Set())
  const toggleBranch = (id: string) =>
    setCollapsed((current) => {
      const next = new Set(current)
      if (!next.delete(id)) next.add(id)
      return next
    })
  // Opening a requirement, or confirming its move, opens the path to it.
  const selectedPath = useMemo(
    () => requirementAncestors(liveRequirements, selectedId).join('\n'),
    [liveRequirements, selectedId],
  )
  useEffect(() => {
    const path = selectedPath.split('\n')
    setCollapsed((current) =>
      path.some((id) => current.has(id)) ? new Set([...current].filter((id) => !path.includes(id))) : current,
    )
  }, [selectedId, selectedPath])
  const visibleArchived = useMemo(
    () => visibleRequirements(archivedRequirements, query, sort, direction),
    [archivedRequirements, direction, query, sort],
  )

  useEffect(() => {
    const follow = () => {
      const target = readOverviewAnchor(window.location.hash)
      if (target) setOpenOverview(target)
    }
    window.addEventListener('hashchange', follow)
    return () => window.removeEventListener('hashchange', follow)
  }, [])

  // A form belongs to the place that opened it, so Back never leaves it open
  // over another document.
  const [form, setForm] = useState<{ workspace: string; selectedId?: string; proposal: RequirementProposal }>()
  const shownForm =
    form?.workspace === workspace && (form.selectedId === undefined || form.selectedId === selectedId)
      ? form
      : undefined
  const formOpen = Boolean(shownForm)
  // Without this, Back and then Forward would open the form again, empty.
  useEffect(() => {
    if (form && !formOpen) setForm(undefined)
  }, [form, formOpen])
  // The last requirement that a form on this page proposed, and the selection
  // that its address replaces.
  const [proposed, setProposed] = useState<{ workspace: string; id: string }>()
  const justProposed = proposed?.workspace === workspace && proposed.id === selectedId
  const leaving = useRef<string | undefined>(undefined)

  useEffect(() => {
    if (leaving.current !== selectedId) leaving.current = undefined
    // The address of a sent proposal is still on its way, so the fallback must
    // not take its place.
    if (formOpen || leaving.current !== undefined) return
    if (!requirements?.length) return
    // The list can lack a new requirement when its refresh failed. The server
    // already accepted its proposal, so the requirement exists.
    if (justProposed || requirements.some((item) => item.requirement.id === selectedId)) return
    const fallback = requirements.find((item) => !item.requirement.archived) ?? requirements[0]
    void navigate({
      to: '/w/$workspaceId/requirements',
      params: { workspaceId: workspace },
      search: { requirement: fallback.requirement.id },
      replace: true,
    })
  }, [formOpen, justProposed, navigate, requirements, selectedId])
  const selected = requirements?.find((item) => item.requirement.id === selectedId)
  // A deep-linked requirement renders from its detail read while the list is
  // still loading, so the list no longer gates the canvas. Once the list
  // answers, list membership decides again: an unlisted ID shows no canvas
  // while the effect above replaces it. A detail error before the list
  // answers waits for the list, so a missing ID redirects instead of showing
  // an error (component-web-document-surfaces).
  const canvasShown =
    Boolean(selectedId) &&
    (requirements
      ? Boolean(selected) || justProposed
      : !openOverview && !error && Boolean(detail.data || detail.isLoading))
  const openOverviewDocument = overviews.find((document) => document.id === openOverview?.id)

  const selectRequirement = (requirement: string) => {
    setOpenOverview(undefined)
    void navigate({
      to: '/w/$workspaceId/requirements',
      params: { workspaceId: workspace },
      search: { requirement },
      replace: true,
    })
  }

  const openForm = (proposal: RequirementProposal) =>
    setForm({ workspace, selectedId: proposal.kind === 'create' ? undefined : selectedId, proposal })
  const createButton = (
    <Button size="sm" onClick={() => openForm({ kind: 'create' })}>
      <Plus /> Create requirement
    </Button>
  )

  // Each write carries the workspace and the overview it started from, so an
  // answer that arrives after the person moved on never lands on another one.
  const refreshOverviews = (target: { workspace: string }) =>
    client.invalidateQueries({ queryKey: ['reference-documents', target.workspace] })
  const upload = useMutation({
    mutationFn: (target: { workspace: string; file: File; id?: string }) =>
      uploadReferenceDocument(target.workspace, target.file, target.id),
    // A refused re-upload can mean that somebody else deleted the overview, so
    // the list is read again then too.
    onSettled: (_version, failure, target) => (target.id || !failure ? refreshOverviews(target) : undefined),
  })
  const uploadError = upload.variables?.workspace === workspace ? upload.error : null
  // The list still shows a deleted overview as live until it is read again.
  // Remembering the delete keeps its controls off, even when that read fails.
  const [removedOverviews, setRemovedOverviews] = useState<{ workspace: string; id: string }[]>([])
  const remove = useMutation({
    mutationFn: (target: { workspace: string; id: string }) => deleteReferenceDocument(target.workspace, target.id),
    onSuccess: (_answer, target) => {
      setRemovedOverviews((current) => [...current, target])
      return refreshOverviews(target)
    },
  })
  const overviewListError = overviewList.error && (
    <OverviewListError
      reason={errorMessage(overviewList.error, 'No reason was given.')}
      retrying={overviewList.isFetching}
      retry={() => void overviewList.refetch()}
    />
  )

  return (
    <div className="flex h-full min-h-0 flex-col">
      <PageHeader title="Requirements" description="What this product should do, written down and confirmed.">
        {canPropose && (
          <>
            <ResumeInterviews />
            <Link
              to="/w/$workspaceId/start"
              params={{ workspaceId: workspace }}
              search={{ area: true }}
              className="inline-flex h-7 items-center rounded-md border border-border bg-card px-2.5 text-xs font-medium shadow-xs hover:border-edge hover:bg-raised/60"
            >
              Add area
            </Link>
            {createButton}
          </>
        )}
      </PageHeader>
      {shownForm && canPropose && (
        <RequirementProposalDialog
          proposal={shownForm.proposal}
          onClose={() => setForm(undefined)}
          onProposed={({ id, version }) => {
            leaving.current = selectedId
            setProposed({ workspace, id })
            setForm(undefined)
            setOpenOverview(undefined)
            void navigate({
              to: '/w/$workspaceId/requirements',
              params: { workspaceId: workspace },
              // Without a base, the comparison starts from the version that is
              // current now. Another person can confirm one while this proposal
              // is on its way, and the old base would then hide that its text
              // comes back out.
              search: { requirement: id, tab: 'changes', target: version },
            })
          }}
        />
      )}

      <div className="flex min-h-0 flex-1 flex-col lg:flex-row">
        <DocumentTree>
          <DocumentTreeGroup label="Product overviews">
            {liveOverviews.map((document) => (
              <DocumentTreeItem
                key={document.id}
                label={document.name}
                selected={openOverview?.id === document.id}
                onClick={() => setOpenOverview({ id: document.id })}
              />
            ))}
            {!openOverviewDocument && overviewListError && <div className="px-2 py-1.5">{overviewListError}</div>}
            {overviewsLoaded && liveOverviews.length === 0 && (
              <DocumentTreeNote>Add a product overview, personas, or a glossary.</DocumentTreeNote>
            )}
            {canManageReferenceDocuments && (
              <div className="px-2 pt-2">
                <label className="flex cursor-pointer items-center justify-center gap-2 rounded-md border border-dashed border-edge px-2 py-2 text-xs font-medium text-muted transition-colors hover:border-primary/40 hover:bg-surface hover:text-primary">
                  <FileUp className="size-3.5" /> {upload.isPending ? 'Uploading…' : 'Add Markdown'}
                  <input
                    className="hidden"
                    type="file"
                    accept=".md,.markdown,text/markdown"
                    disabled={upload.isPending}
                    onChange={(event) => {
                      const file = event.target.files?.[0]
                      if (file) upload.mutate({ workspace, file })
                      event.currentTarget.value = ''
                    }}
                  />
                </label>
                {uploadError && !upload.variables?.id && (
                  <p className="mt-2 text-xs text-failure">
                    {errorMessage(uploadError, 'Could not add that overview.')}
                  </p>
                )}
              </div>
            )}
          </DocumentTreeGroup>
          {deletedOverviews.length > 0 && (
            <DocumentTreeGroup label="Deleted overviews">
              {deletedOverviews.map((document) => (
                <DocumentTreeItem
                  key={document.id}
                  label={document.name}
                  meta={`Deleted ${formatDate(document.deleted_at)}`}
                  selected={openOverview?.id === document.id}
                  onClick={() => setOpenOverview({ id: document.id })}
                />
              ))}
            </DocumentTreeGroup>
          )}

          <DocumentTreeGroup label="Requirements">
            <DocumentTreeToolbar
              searchLabel="Search requirements"
              sortLabel="Sort requirements by"
              query={query}
              onQueryChange={setQuery}
              options={[
                { value: 'updated', label: 'Updated', initialDirection: 'descending' },
                { value: 'created', label: 'Created', initialDirection: 'descending' },
                { value: 'name', label: 'Name', initialDirection: 'ascending' },
              ]}
              sort={sort}
              direction={direction}
              onSortChange={(nextSort, nextDirection) => {
                setSort(nextSort as DocumentSort)
                setDirection(nextDirection)
              }}
            />
            {visible.length > 0 && (
              <RequirementTree
                nodes={visible}
                selectedId={openOverview ? '' : selectedId}
                collapsed={collapsed}
                onToggle={query.trim() ? undefined : toggleBranch}
                onSelect={selectRequirement}
                attentionCount={requirementAttentionCount}
              />
            )}
            {isLoading && <DocumentTreeNote>Loading requirements…</DocumentTreeNote>}
            {!isLoading && !error && liveRequirements.length === 0 && !query && (
              <DocumentTreeNote>No active requirements.</DocumentTreeNote>
            )}
            {Boolean(liveRequirements.length) && visible.length === 0 && (
              <DocumentTreeNote>No requirements match your search.</DocumentTreeNote>
            )}
          </DocumentTreeGroup>
          {archivedRequirements.length > 0 && (
            <DocumentTreeGroup label="Archived" collapsible defaultOpen={false}>
              {visibleArchived.map((item) => (
                <DocumentTreeItem
                  key={item.requirement.id}
                  label={item.requirement.title}
                  meta={
                    dismissalArchiveDescription(item.requirement) ??
                    (item.requirement.superseded_by?.length
                      ? `Superseded by ${item.requirement.superseded_by.join(', ')}`
                      : undefined)
                  }
                  title={
                    dismissalArchiveDescription(item.requirement) ??
                    (item.requirement.superseded_by?.length
                      ? `Superseded by ${item.requirement.superseded_by.join(', ')}`
                      : undefined)
                  }
                  tooltip={
                    <>
                      <p className="max-w-36 whitespace-pre-wrap break-words">
                        {dismissalArchiveDescription(item.requirement)}
                      </p>
                      <SuccessorLinks ids={item.requirement.superseded_by} compact />
                    </>
                  }
                  selected={!openOverview && selectedId === item.requirement.id}
                  onClick={() => selectRequirement(item.requirement.id)}
                />
              ))}
              {visibleArchived.length === 0 && (
                <DocumentTreeNote>No archived requirements match your search.</DocumentTreeNote>
              )}
            </DocumentTreeGroup>
          )}
        </DocumentTree>

        <section aria-label="Requirement document" className="min-w-0 flex-1 overflow-y-auto">
          <div className="mx-auto max-w-4xl px-4 py-6 sm:px-6 lg:px-8 lg:py-8">
            {!workspace && <EmptyMessage>Choose a workspace to open its requirements.</EmptyMessage>}
            {isLoading && !canvasShown && <EmptyMessage>Loading requirements…</EmptyMessage>}
            {error && <EmptyMessage tone="failure">{errorMessage(error, 'Could not load requirements.')}</EmptyMessage>}
            {openOverviewDocument ? (
              <OverviewCanvas
                key={openOverviewDocument.id}
                document={openOverviewDocument}
                workspace={workspace}
                initialVersion={openOverview?.version}
                upload={(file) => upload.mutate({ workspace, file, id: openOverviewDocument.id })}
                uploading={upload.isPending}
                uploadError={
                  uploadError && upload.variables?.id === openOverviewDocument.id
                    ? errorMessage(uploadError, 'Could not re-upload this overview.')
                    : undefined
                }
                remove={() => remove.mutate({ workspace, id: openOverviewDocument.id })}
                removing={remove.isPending}
                removed={removedOverviews.some(
                  (target) => target.workspace === workspace && target.id === openOverviewDocument.id,
                )}
                listError={overviewListError}
              />
            ) : (
              <>
                {requirements?.length === 0 && (
                  <Card className="mt-2 rounded-xl border-dashed">
                    <CardContent className="flex min-h-56 flex-col items-center justify-center text-center">
                      <span className="mb-3 flex size-10 items-center justify-center rounded-full bg-primary-soft text-primary">
                        <ListChecks className="size-5" />
                      </span>
                      <h2 className="text-base font-semibold">Nothing written down yet</h2>
                      <p className="mt-2 max-w-md text-sm leading-6 text-muted">
                        Requirements say what this product should do. Each one arrives as a proposed version for you to
                        read and confirm here.
                      </p>
                      {canPropose && <div className="mt-4">{createButton}</div>}
                    </CardContent>
                  </Card>
                )}
                {canvasShown && (
                  <RequirementCanvas
                    key={selectedId}
                    detail={detail}
                    requirements={requirements ?? []}
                    onPropose={openForm}
                  />
                )}
              </>
            )}
          </div>
        </section>
      </div>
    </div>
  )
}

function readOverviewAnchor(hash: string) {
  const match = referenceAnchor.exec(hash.replace(/^#/, ''))
  return match ? { id: match[1], version: Number(match[2]) } : undefined
}

function OverviewListError({ reason, retrying, retry }: { reason: string; retrying: boolean; retry: () => void }) {
  return (
    <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-failure">
      <span className="min-w-0 break-words">Could not load product overviews: {reason}</span>
      <Button variant="outline" size="sm" disabled={retrying} onClick={retry}>
        <RotateCcw className="size-3.5" /> {retrying ? 'Loading…' : 'Try again'}
      </Button>
    </div>
  )
}

/**
 * A product overview reads on the same canvas as a requirement: the Markdown
 * is the hero, and its version history, comparison, and file actions sit under
 * it. Overviews are uploaded source material, so they
 * carry no machinery signals and no attention surface. A deleted overview
 * keeps its history here and offers no file action.
 */
function OverviewCanvas({
  document,
  workspace,
  initialVersion,
  upload,
  uploading,
  uploadError,
  remove,
  removing,
  removed,
  listError,
}: {
  document: ReferenceDocument
  workspace: string
  initialVersion?: number
  upload: (file: File) => void
  uploading: boolean
  uploadError?: string
  remove: () => void
  removing: boolean
  /** This page deleted the overview, although the list may still show it as live. */
  removed: boolean
  listError: ReactNode
}) {
  const canManageReferenceDocuments = useWorkspaceCapability('manage_reference_documents')
  // A link that names version 0 names no version, so it opens the current one.
  const openingVersion = initialVersion || document.current_version
  const [selectedVersion, setSelectedVersion] = useState(openingVersion)
  const heading = useRef<HTMLHeadingElement>(null)
  const actionsHeldFocus = useRef(false)
  const shownLive = useRef(!document.deleted)
  const openedAddress = useRef(initialVersion)
  // A new current version or a new address opens its version. The read that
  // reports the overview as deleted can carry a new current version too, and a
  // person who reads one version then must not end up in another. This effect
  // stands before the next one, which ends the live state that it asks about.
  useEffect(() => {
    const addressChanged = openedAddress.current !== initialVersion
    openedAddress.current = initialVersion
    if (document.deleted && shownLive.current && !addressChanged) return
    setSelectedVersion(openingVersion)
  }, [initialVersion, openingVersion, document.id, document.current_version, document.deleted])
  // The file actions leave when the overview becomes deleted. The heading takes
  // the focus that they held, so a keyboard keeps its place on this canvas.
  useEffect(() => {
    if (!document.deleted || !shownLive.current) return
    shownLive.current = false
    if (removed || actionsHeldFocus.current) heading.current?.focus()
  }, [document.deleted, removed])
  const {
    data: history,
    isPending,
    isPlaceholderData,
    error,
  } = useQuery({
    queryKey: ['reference-document-versions', workspace, document.id, document.current_version],
    queryFn: () => fetchReferenceDocumentVersions(workspace, document.id),
    // The history on screen stays while the longer one of a deleted overview
    // loads, so the text, the comparison and the picker keep their place.
    placeholderData: (previous, previousQuery) =>
      document.deleted && previousQuery?.queryKey[1] === workspace ? previous : undefined,
  })
  // The earlier history cannot tell that a version does not exist.
  const waiting = isPlaceholderData && !history?.some((version) => version.version === selectedVersion)
  const versions = (!waiting && history) || []
  const isLoading = isPending || waiting
  // A missing version stays missing. Another version in its place would show a
  // reader of a link text that the link does not name.
  const selected = versions.find((version) => version.version === selectedVersion)
  const versionUnavailable = !isLoading && !error && !selected
  const prior = selected?.supersedes_version
    ? versions.find((version) => version.version === selected.supersedes_version)
    : undefined
  return (
    <article id={selected ? `reference-${document.id}-v${selected.version}` : undefined} className="scroll-mt-6">
      <header className="mb-8 flex flex-wrap items-start justify-between gap-4 border-b border-border pb-6">
        <div className="min-w-[14rem] flex-1">
          <span className="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2 py-0.5 text-xs font-medium text-muted">
            <FileText className="size-3" /> Product overview
          </span>
          <h2 ref={heading} tabIndex={-1} className="mt-2.5 text-2xl font-semibold tracking-tight">
            {document.name}
          </h2>
          <div className="mt-3 flex flex-wrap items-center gap-1.5">
            <Badge variant="mono">v{document.current_version}</Badge>
            <Badge variant="outline">Reference material</Badge>
            {document.deleted && (
              <Badge variant="outline">
                <time dateTime={document.deleted_at}>Deleted {formatDate(document.deleted_at)}</time>
              </Badge>
            )}
          </div>
        </div>
        {canManageReferenceDocuments && !document.deleted && (
          <OverviewActions
            name={document.name}
            upload={upload}
            uploading={uploading}
            uploadBlocked={uploading || removed}
            remove={remove}
            removeBlocked={removing || removed}
            heldFocus={actionsHeldFocus}
          />
        )}
        {uploadError && (
          <p role="alert" className="w-full text-xs text-failure">
            {uploadError}
          </p>
        )}
        {listError && <div className="w-full">{listError}</div>}
      </header>
      {isLoading && <p className="text-sm text-muted">Loading version history…</p>}
      {error && <p className="text-sm text-failure">{errorMessage(error, 'Could not load version history.')}</p>}
      {versionUnavailable && (
        <p className="text-sm text-muted">Version {selectedVersion} is unavailable for this overview.</p>
      )}
      {selected && <MarkdownProse>{withoutLeadingTitle(selected.content, document.name)}</MarkdownProse>}
      {(versions.length > 1 || (versions.length === 1 && versionUnavailable)) && (
        <label
          className="mt-8 block max-w-xs border-t border-border pt-4 text-xs font-medium"
          htmlFor="overview-version"
        >
          Read version
          <select
            id="overview-version"
            className="mt-1 h-8 w-full rounded-md border border-border bg-card px-2 text-xs"
            value={selected?.version ?? ''}
            onChange={(event) => setSelectedVersion(Number(event.target.value))}
          >
            {!selected && (
              <option value="" disabled>
                v{selectedVersion} · unavailable
              </option>
            )}
            {[...versions].reverse().map((version) => (
              <option key={version.version} value={version.version}>
                v{version.version} · {version.filename}
              </option>
            ))}
          </select>
        </label>
      )}
      {prior && selected && <OverviewDiff prior={prior} current={selected} />}
    </article>
  )
}

/** The file actions of a live overview, for a person who may manage overviews. */
function OverviewActions({
  name,
  upload,
  uploading,
  uploadBlocked,
  remove,
  removeBlocked,
  heldFocus,
}: {
  name: string
  upload: (file: File) => void
  uploading: boolean
  uploadBlocked: boolean
  remove: () => void
  removeBlocked: boolean
  heldFocus: RefObject<boolean>
}) {
  const actions = useRef<HTMLDivElement>(null)
  // The browser drops focus without an event when a focused control leaves the
  // page. This cleanup runs while the controls are still there, so it can tell.
  useLayoutEffect(() => {
    const node = actions.current
    return () => {
      heldFocus.current = Boolean(node?.contains(window.document.activeElement))
    }
  }, [heldFocus])
  return (
    <div ref={actions} className="flex shrink-0 flex-wrap items-center gap-2">
      <label
        className={`inline-flex h-8 cursor-pointer items-center gap-1.5 whitespace-nowrap rounded-md border border-edge bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-surface ${uploadBlocked ? 'pointer-events-none opacity-40' : ''}`}
      >
        <FileUp className="size-3.5" /> {uploading ? 'Uploading…' : 'Re-upload'}
        <input
          className="hidden"
          type="file"
          accept=".md,.markdown,text/markdown"
          disabled={uploadBlocked}
          onChange={(event) => {
            const file = event.target.files?.[0]
            if (file) upload(file)
            event.currentTarget.value = ''
          }}
        />
      </label>
      <Button
        variant="destructive"
        size="sm"
        disabled={removeBlocked}
        onClick={() => {
          if (window.confirm(`Delete ${name}? It will leave the active list. You can still read its saved versions.`))
            remove()
        }}
      >
        <Trash2 className="size-3.5" /> Delete
      </Button>
    </div>
  )
}

function OverviewDiff({ prior, current }: { prior: ReferenceDocumentVersion; current: ReferenceDocumentVersion }) {
  const [open, setOpen] = useState(false)
  return (
    <details
      className="mt-4 rounded-lg border border-border bg-surface/40"
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="cursor-pointer px-4 py-3 text-sm font-medium">Compared with v{prior.version}</summary>
      <VersionDiff
        left={{
          content: prior.content,
          paneClassName: 'bg-card',
          preClassName: 'max-h-72 overflow-auto whitespace-pre-wrap p-3 text-[11px]',
        }}
        right={{
          content: current.content,
          paneClassName: 'bg-card',
          preClassName: 'max-h-72 overflow-auto whitespace-pre-wrap p-3 text-[11px]',
        }}
        bounded
        enabled={open}
      />
    </details>
  )
}

function requirementDetailQuery(workspace: string, requirementId: string) {
  return {
    queryKey: ['requirement', workspace, requirementId],
    queryFn: ({ signal }: { signal: AbortSignal }) => fetchRequirement(requirementId, workspace, signal),
  }
}

function RequirementCanvas({
  detail,
  requirements,
  onPropose,
}: {
  detail: UseQueryResult<RequirementView>
  requirements: RequirementSummary[]
  onPropose: (proposal: RequirementProposal) => void
}) {
  const { workspace } = useWorkspaceSelection()
  const reviewSearch = useSearch({ from: '/w/$workspaceId/requirements' })
  const client = useQueryClient()
  const canConfirm = useWorkspaceCapability('confirm_documents')
  const { data: item, error, isLoading } = detail
  const requirementId = item?.requirement.id ?? reviewSearch.requirement ?? ''
  const place = `requirement:${workspace}:${requirementId}`
  const view = `${workspace}:${requirementId}:${reviewSearch.tab}:${reviewSearch.base}:${reviewSearch.target}`
  // The confirmed version of the view that offers to attach the requirement.
  const [attachmentOffer, setAttachmentOffer] = useState<string | null>(null)
  // The offer ends with its view, so Back and Forward do not open it again.
  useEffect(() => () => setAttachmentOffer(null), [view])
  // A failed read of the document replaces the canvas below, so the confirm
  // and its refusal live here.
  const confirm = useVersionConfirm({
    place,
    allowed: canConfirm,
    view,
    shown:
      item && !error && !item.requirement.archived
        ? { expected: item.current_version?.version ?? 0, pending: item.pending_versions }
        : null,
    document: detail,
    onConfirmed: (target) => {
      if (target.workspace === workspace && target.id === requirementId) setAttachmentOffer(view)
    },
    refresh: (target) =>
      Promise.all([
        client.invalidateQueries({ queryKey: ['pending-proposals', target.workspace] }),
        client.invalidateQueries({ queryKey: ['activity', target.workspace] }),
        client.invalidateQueries({ queryKey: ['task', target.workspace] }),
        client.invalidateQueries({ queryKey: ['requirements', target.workspace] }),
        client.invalidateQueries({ queryKey: ['requirement', target.workspace, target.id] }),
        client.invalidateQueries({ queryKey: ['document-events', target.workspace, 'requirement', target.id] }),
        client.invalidateQueries({ queryKey: ['requirement-versions', target.workspace, target.id] }),
      ]),
  })

  return (
    <>
      {confirm.dialog}
      {isLoading ? (
        <EmptyMessage>Loading requirement…</EmptyMessage>
      ) : error && confirm.notice ? (
        <section className="rounded-lg border border-border bg-card px-4 py-3.5">
          <h2 data-confirm-heading={place} tabIndex={-1} className="mb-1 text-sm font-medium outline-none">
            {item ? `${item.requirement.title} · ` : ''}
            {confirm.notice.title}
          </h2>
          {confirm.notice.body}
        </section>
      ) : error || !item ? (
        <EmptyMessage tone="failure">
          {error ? errorMessage(error, 'Could not load this requirement.') : 'Could not load this requirement.'}
        </EmptyMessage>
      ) : (
        <RequirementDetailCanvas
          key={view}
          item={item}
          requirements={requirements}
          search={reviewSearch}
          confirm={confirm}
          headingKey={place}
          offersAttachment={attachmentOffer === view}
          onAttachmentClose={() => setAttachmentOffer(null)}
          onPropose={onPropose}
        />
      )}
    </>
  )
}

function RequirementDetailCanvas({
  item,
  requirements,
  search,
  confirm,
  headingKey,
  offersAttachment,
  onAttachmentClose,
  onPropose,
}: {
  item: RequirementView
  requirements: RequirementSummary[]
  search: ReviewSearch & { requirement?: string; session?: string }
  confirm: VersionConfirm
  headingKey: string
  offersAttachment: boolean
  onAttachmentClose: () => void
  onPropose: (proposal: RequirementProposal) => void
}) {
  const history = useDocumentEvents('requirement', item.requirement.id, search.tab === 'history')
  const { workspace } = useWorkspaceSelection()
  const canOperate = useWorkspaceCapability('operate_gates')
  const canManageWorkspace = useWorkspaceCapability('manage_workspace')
  const canConfirm = useWorkspaceCapability('confirm_documents')
  const client = useQueryClient()
  const servingTasks = item.serving_tasks ?? []
  const {
    data: versions = [],
    error: versionsError,
    isLoading: versionsLoading,
  } = useQuery({
    queryKey: ['requirement-versions', workspace, item.requirement.id],
    queryFn: ({ signal }) => fetchRequirementVersions(item.requirement.id, workspace, signal),
  })
  const navigate = useNavigate()
  const onReviewChange = (next: ReviewSearch) =>
    navigate({
      to: '/w/$workspaceId/requirements',
      params: { workspaceId: workspace },
      search: { ...search, ...next, base: next.base, target: next.target },
      hash: window.location.hash.slice(1),
    })
  const reviewVersions = [
    ...new Map(
      [...versions, ...item.pending_versions, ...(item.current_version ? [item.current_version] : [])].map((v) => [
        v.version,
        v,
      ]),
    ).values(),
  ]
  const displayed = selectedReviewVersion(reviewVersions, item.current_version, search)
  // The detail read carries the confirmed version and the open proposals.
  // When it holds the version Document selects (the confirmed version, else
  // the first proposal, or an explicit target), Document renders before the
  // version list answers. Otherwise Document waits for the list, so the last
  // version or the unavailable-version state never shows early
  // (component-web-document-surfaces).
  const documentReady = Boolean(
    selectedReviewVersion(
      [...(item.current_version ? [item.current_version] : []), ...item.pending_versions],
      item.current_version,
      search,
    ),
  )
  const reviewed = changesTargetVersion(reviewVersions, item.current_version, search)
  const pendingEdit = item.pending_versions.find((version) => version.version === reviewed?.version)
  const reviewedEdit =
    search.tab === 'changes' &&
    !item.requirement.archived &&
    item.current_version &&
    pendingEdit &&
    pendingEdit.content !== item.current_version.content
      ? { before: item.current_version, after: pendingEdit }
      : undefined
  const { data: referenceDocuments = [] } = useQuery(referenceDocumentsQuery(workspace))
  const { data: systemDesigns = [] } = useQuery({
    queryKey: ['system-designs', workspace],
    queryFn: () => fetchSystemDesigns(workspace),
    enabled: Boolean(workspace),
    staleTime: 60_000,
  })
  // Successor candidates come from the page's list, which includes archived
  // requirements, so the page sends one list request.
  const successorCandidates = useMemo<SuccessorCandidate[]>(
    () => [
      ...requirements
        .filter((candidate) => candidate.requirement.id !== item.requirement.id && !candidate.requirement.archived)
        .map((candidate) => ({
          id: candidate.requirement.id,
          title: candidate.requirement.title,
          kind: 'requirement' as const,
        })),
      ...systemDesigns
        .filter((candidate) => !candidate.document.archived)
        .map((candidate) => ({
          id: candidate.document.id,
          title: candidate.document.title,
          kind: 'system_design' as const,
        })),
    ],
    [item.requirement.id, requirements, systemDesigns],
  )
  useEffect(() => {
    if (!displayed || !/^#(?:req|ac)-/i.test(window.location.hash)) return
    const id = window.location.hash.slice(1).toLowerCase()
    requestAnimationFrame(() => documentGlobalByID(id)?.scrollIntoView())
  }, [displayed, versionsLoading, search.tab])
  const [dismissTarget, setDismissTarget] = useState<RequirementVersion | null>(null)
  const canPropose = useWorkspaceCapability('propose_documents')
  // An edit or a move starts from the text on screen, so the page offers them
  // only while it shows the current confirmed version.
  const changeable =
    canPropose &&
    !item.requirement.archived &&
    (!search.tab || search.tab === 'document') &&
    displayed &&
    displayed.version === item.current_version?.version
      ? {
          requirement: item.requirement,
          version: item.current_version,
          pending: item.pending_versions.map((version) => version.version),
        }
      : undefined
  const [reviseTarget, setReviseTarget] = useState<RequirementVersion | null>(null)
  const [archiveDialogOpen, setArchiveDialogOpen] = useState(false)
  const dismiss = useMutation({
    mutationFn: ({ version, note }: { version: number; note: string }) =>
      dismissRequirementVersion(workspace, item.requirement.id, version, note),
    onSuccess: () => setDismissTarget(null),
    onSettled: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ['requirements', workspace] }),
        client.invalidateQueries({ queryKey: ['requirement', workspace, item.requirement.id] }),
        client.invalidateQueries({ queryKey: ['document-events', workspace, 'requirement', item.requirement.id] }),
        client.invalidateQueries({ queryKey: ['requirement-versions', workspace, item.requirement.id] }),
        client.invalidateQueries({ queryKey: ['pending-proposals', workspace] }),
        client.invalidateQueries({ queryKey: ['activity', workspace] }),
        client.invalidateQueries({ queryKey: ['task', workspace] }),
      ])
    },
  })
  const archive = useMutation({
    mutationFn: (supersededBy: string[] = []) =>
      item.requirement.archived
        ? restoreRequirement(workspace, item.requirement.id)
        : archiveRequirement(workspace, item.requirement.id, supersededBy),
    onSuccess: () => setArchiveDialogOpen(false),
    onSettled: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ['requirements', workspace] }),
        client.invalidateQueries({ queryKey: ['requirement', workspace, item.requirement.id] }),
        client.invalidateQueries({ queryKey: ['document-events', workspace, 'requirement', item.requirement.id] }),
        client.invalidateQueries({ queryKey: ['pending-proposals', workspace] }),
      ])
    },
  })
  const upload = useMutation({
    mutationFn: (file: File) => uploadArtifact(workspace, file, undefined, item.requirement.id),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['requirements', workspace] })
      void client.invalidateQueries({ queryKey: ['requirement', workspace, item.requirement.id] })
      void client.invalidateQueries({ queryKey: ['artifacts', workspace] })
    },
  })
  const refreshRequirement = async () => {
    await Promise.all([
      client.invalidateQueries({ queryKey: ['requirements', workspace] }),
      client.invalidateQueries({ queryKey: ['requirement', workspace, item.requirement.id] }),
      client.invalidateQueries({ queryKey: ['tasks', workspace] }),
    ])
  }
  const acknowledgeStaleness = useMutation({
    mutationFn: (signalID: string) => acknowledgeRequirementStaleness(workspace, item.requirement.id, signalID),
    onSettled: refreshRequirement,
  })
  const fileStalenessFollowUp = useMutation({
    mutationFn: (signalID: string) => createRequirementStalenessFollowUp(workspace, item.requirement.id, signalID),
    onSettled: refreshRequirement,
  })

  const deliveries = item.staleness?.deliveries ?? []
  const suspectDeliveries = deliveries.filter((delivery) => delivery.needs_attention)
  const routineDeliveries = deliveries.filter((delivery) => !delivery.needs_attention)
  // Every entry below already exists as machinery state; this surface only
  // decides where it is voiced, and it is the only place it is voiced (AC-1.2).
  // A refusal shows in the row of its version. The reload can remove that row,
  // and the refusal then shows above the list.
  const noticeInRow =
    !item.requirement.archived && item.pending_versions.some((version) => version.version === confirm.notice?.version)
  const attention: AttentionItem[] = [
    ...suspectDeliveries.map((delivery) => ({
      id: `staleness-${delivery.task_id}-${delivery.at}`,
      title: `${delivery.label} may have moved past the confirmed intent`,
      detail: (
        <div>
          <Disclosure
            title={`${delivery.label} delivered ${formatDate(delivery.at)}`}
            content={`${delivery.label} delivered ${formatDate(delivery.at)}`}
          >
            {delivery.reasons.join(' · ')}
          </Disclosure>
          <p className="mt-1 font-mono text-[11px] text-faint">
            Task {delivery.task_id} · {delivery.event_kind} #{delivery.delivery_event_id}
          </p>
          {(delivery.pinned_version || delivery.current_version) && (
            <p className="text-[11px] text-faint">
              Served v{delivery.pinned_version || 'unknown'} · current at delivery v
              {delivery.current_version || 'unknown'}
            </p>
          )}
        </div>
      ),
      action: (
        <>
          <Link
            to="/w/$workspaceId/tasks/$taskId"
            params={{ workspaceId: workspace, taskId: delivery.task_id }}
            className="text-xs font-medium text-primary hover:underline"
          >
            Inspect task
          </Link>
          {delivery.url && (
            <a
              className="text-xs font-medium text-primary hover:underline"
              href={delivery.url}
              target="_blank"
              rel="noreferrer"
            >
              Open PR <ExternalLink className="inline size-3" />
            </a>
          )}
          {canManageWorkspace && (
            <>
              <Button
                size="sm"
                variant="secondary"
                disabled={fileStalenessFollowUp.isPending || acknowledgeStaleness.isPending}
                onClick={() => fileStalenessFollowUp.mutate(delivery.signal_id)}
              >
                File a task
              </Button>
              <Button
                size="sm"
                variant="ghost"
                disabled={acknowledgeStaleness.isPending || fileStalenessFollowUp.isPending}
                onClick={() => acknowledgeStaleness.mutate(delivery.signal_id)}
              >
                Dismiss
              </Button>
            </>
          )}
        </>
      ),
      error:
        acknowledgeStaleness.variables === delivery.signal_id && acknowledgeStaleness.error
          ? errorMessage(acknowledgeStaleness.error, 'Could not dismiss this signal.')
          : fileStalenessFollowUp.variables === delivery.signal_id && fileStalenessFollowUp.error
            ? errorMessage(fileStalenessFollowUp.error, 'Could not file a follow-up task.')
            : undefined,
    })),
    // A truncated lineage walk cannot prove the absence of newer delivery, so
    // partial evaluation is voiced rather than reported as alignment. It is a
    // machinery signal like any other and belongs here.
    ...(item.staleness?.partial_evaluation
      ? [
          {
            id: 'staleness-partial',
            title: 'Staleness could only be partially evaluated',
            detail: <>The bounded delivery lineage was truncated, so newer delivery may not be reflected here.</>,
          },
        ]
      : []),
    ...(item.staleness?.active_drift ?? []).map((entry) => {
      const contextual = Boolean(
        entry.system_design_id || (entry.requirement_id && entry.requirement_id !== item.requirement.id),
      )
      const subject = systemDesignSubject(systemDesigns, entry.system_design_id)
      return {
        id: `drift-${entry.id}`,
        countable: !contextual,
        title: contextual
          ? `Code changed in ${entry.repository} and hasn't reached ${subject.title}`
          : `Code changed in ${entry.repository} without reaching this document`,
        detail: (
          <>
            {contextual && entry.system_design_id && (
              <span className="mr-1">
                Subject:{' '}
                <Link
                  to="/w/$workspaceId/system-design"
                  params={{ workspaceId: workspace }}
                  search={{ document: entry.system_design_id }}
                  className="font-medium text-primary hover:underline"
                >
                  {subject.title}
                </Link>
                {' · '}
              </span>
            )}
            {(entry.matching_paths ?? []).join(', ') || 'No file list was recorded for this change.'}
            <span className="ml-1 text-faint">· seen {formatDate(entry.detected_at)}</span>
          </>
        ),
        action: (
          <>
            {entry.source_url && (
              <a
                className="inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline"
                href={entry.source_url}
                target="_blank"
                rel="noreferrer"
              >
                Open the change <ExternalLink className="size-3" />
              </a>
            )}
            {canManageWorkspace && (
              <DriftResolutionForm
                drift={entry}
                surface="requirement"
                workspace={workspace}
                requirementID={item.requirement.id}
                onResolved={() =>
                  Promise.all([
                    client.invalidateQueries({ queryKey: ['requirements', workspace] }),
                    client.invalidateQueries({ queryKey: ['requirement', workspace] }),
                    client.invalidateQueries({ queryKey: ['requirement-versions', workspace, item.requirement.id] }),
                    client.invalidateQueries({ queryKey: ['system-designs', workspace] }),
                  ])
                }
              />
            )}
          </>
        ),
      }
    }),
    ...item.pending_versions.map((version) => ({
      id: `pending-${version.version}`,
      title: `${item.requirement.title} · Version ${version.version} is waiting for you`,
      detail: (
        <>
          {!item.current_version && (
            <span className="block">
              This document has no confirmed version.
              {item.pending_versions.length === 1 && ` ${dismissalArchiveConsequence}`}
            </span>
          )}
          {parentChanged(item.current_version, version) && (
            <span className="block font-medium text-foreground">
              {item.current_version ? (
                <>
                  Moves this requirement from <ParentReference id={item.current_version.parent_id} /> to{' '}
                  <ParentReference id={version.parent_id} />.
                </>
              ) : (
                <>
                  Proposed parent: <ParentReference id={version.parent_id} />
                </>
              )}
            </span>
          )}
          {originLabels[version.origin]}
          {version.origin_task_id && ` ${version.origin_task_id}`} · {formatDate(version.created_at)}
          {!item.confirmation_eligible && (
            <span className="block">
              A migrated seed needs its first deliberate revision before it can be confirmed.
            </span>
          )}
          {version.derived_from && (
            <RequirementDerivationNotice derivation={version.derived_from} documents={referenceDocuments} />
          )}
          {noticeInRow && confirm.notice?.version === version.version && confirm.notice.body}
        </>
      ),
      action: (
        <>
          {/* Changes is where a pending version is reviewed, so while it shows
              this version the acts replace the link back to it. */}
          {!(search.tab === 'changes' && reviewed?.version === version.version) && (
            <Button
              variant="secondary"
              onClick={() =>
                onReviewChange({ tab: 'changes', target: version.version, base: item.current_version?.version ?? 0 })
              }
            >
              Review changes · v{version.version}
            </Button>
          )}
          {canConfirm &&
          ((search.tab === 'changes' && reviewed?.version === version.version) ||
            ((!search.tab || search.tab === 'document') &&
              (search.target === undefined || displayed?.version === version.version))) ? (
            <>
              <Button
                data-confirm-trigger={confirmTriggerKey('requirement', item.requirement.id, version.version)}
                disabled={confirm.busy || dismiss.isPending || !item.confirmation_eligible}
                title={!item.confirmation_eligible ? 'Revise this migrated seed before confirming it.' : undefined}
                onClick={() =>
                  confirm.start({
                    workspace,
                    kind: 'requirement',
                    id: item.requirement.id,
                    title: item.requirement.title,
                    version: version.version,
                    versions: {
                      expected: item.current_version?.version ?? 0,
                      pending: item.pending_versions,
                      edits: version.content !== item.current_version?.content,
                    },
                  })
                }
              >
                <Check />
                {confirm.sending?.version === version.version ? 'Confirming…' : `Confirm version ${version.version}`}
              </Button>
              {canPropose && (
                <Button
                  variant="secondary"
                  disabled={confirm.busy || dismiss.isPending}
                  onClick={() => setReviseTarget(version)}
                >
                  Revise
                </Button>
              )}
              <Button
                variant="destructive"
                disabled={confirm.busy || dismiss.isPending}
                onClick={() => setDismissTarget(version)}
              >
                <X /> Dismiss
              </Button>
            </>
          ) : null}
        </>
      ),
    })),
  ]

  return (
    <div className="min-w-0">
      {!item.requirement.archived &&
        reviseTarget &&
        item.pending_versions.some((v) => v.version === reviseTarget.version) && (
          <VersionReviseDialog
            target={{
              id: item.requirement.id,
              title: item.requirement.title,
              tier: 'requirement',
              version: reviseTarget.version,
            }}
            onClose={() => setReviseTarget(null)}
          />
        )}
      {!item.requirement.archived &&
        dismissTarget &&
        item.pending_versions.some((v) => v.version === dismissTarget.version) && (
          <VersionDismissDialog
            documentTitle={item.requirement.title}
            version={dismissTarget.version}
            archivesDocument={!item.current_version && item.pending_versions.length === 1}
            pending={dismiss.isPending}
            error={dismiss.error ? errorMessage(dismiss.error, 'Could not dismiss this version.') : undefined}
            onCancel={() => setDismissTarget(null)}
            onConfirm={(note) => dismiss.mutate({ version: dismissTarget.version, note })}
          />
        )}
      {archiveDialogOpen && (
        <ArchiveDocumentDialog
          documentTitle={item.requirement.title}
          candidates={successorCandidates}
          pending={archive.isPending}
          error={archive.error ? errorMessage(archive.error, 'Could not archive this requirement.') : undefined}
          onCancel={() => setArchiveDialogOpen(false)}
          onConfirm={(supersededBy) => archive.mutate(supersededBy)}
        />
      )}
      {!item.requirement.archived && canOperate && offersAttachment && (
        <CheckpointContextOffer
          requirementId={item.requirement.id}
          requirementTitle={item.requirement.title}
          onClose={onAttachmentClose}
        />
      )}
      <header className="mb-8 flex flex-wrap items-start gap-4 border-b border-border pb-6">
        <div className="min-w-[14rem] flex-1">
          <span className="inline-flex items-center rounded-md border border-border bg-surface px-2 py-0.5 text-xs text-muted">
            {item.requirement.slug}
          </span>
          <h2
            data-confirm-heading={headingKey}
            tabIndex={-1}
            className="mt-2.5 text-2xl font-semibold tracking-tight outline-none"
          >
            {item.requirement.title}
          </h2>
          {!item.current_version && <p className="mt-2 text-sm text-muted">No confirmed version</p>}
          {displayed && (
            <div className="mt-3 flex flex-wrap items-center gap-1.5">
              <Badge variant="mono">{reviewVersionLabel(displayed, Boolean(item.current_version))}</Badge>
              {displayed.confirmed && <Badge variant="positive">Confirmed</Badge>}
              {item.requirement.archived && (
                <Badge
                  variant="outline"
                  title={
                    item.requirement.archived_by && item.requirement.archived_at
                      ? `Archived by ${item.requirement.archived_by} on ${formatDate(item.requirement.archived_at)}`
                      : 'Archived'
                  }
                >
                  Archived
                </Badge>
              )}
              <span className="inline-flex items-center gap-1 whitespace-nowrap text-xs text-faint">
                <Clock className="size-3" />
                {formatDate(displayed.created_at)}
              </span>
              {displayed.origin_task_id && <Badge variant="outline">Task {displayed.origin_task_id}</Badge>}
            </div>
          )}
        </div>
        {/* The document's corner affordance (REQ-3): what this intent reaches
            in work, delivery, and evidence, on demand. */}
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {changeable && (
            <>
              <Button size="sm" variant="secondary" onClick={() => onPropose({ kind: 'edit', ...changeable })}>
                Edit
              </Button>
              <Button size="sm" variant="secondary" onClick={() => onPropose({ kind: 'move', ...changeable })}>
                Move
              </Button>
              <Button
                size="sm"
                variant="secondary"
                onClick={() => onPropose({ kind: 'create', parentId: item.requirement.id })}
              >
                Add child
              </Button>
            </>
          )}
          {canConfirm && !archivedByDismissal(item.requirement) && (
            <Button
              size="sm"
              variant="ghost"
              disabled={archive.isPending}
              onClick={() => (item.requirement.archived ? archive.mutate([]) : setArchiveDialogOpen(true))}
            >
              {item.requirement.archived ? <RotateCcw /> : <Archive />}
              {archive.isPending
                ? item.requirement.archived
                  ? 'Restoring…'
                  : 'Archiving…'
                : item.requirement.archived
                  ? 'Restore'
                  : 'Archive'}
            </Button>
          )}
          <LineageExplorer type="requirement" id={item.requirement.id} />
        </div>
      </header>

      {archive.error && item.requirement.archived && (
        <p className="mb-3 rounded-md bg-failure-soft px-3 py-2 text-xs text-failure">
          {errorMessage(
            archive.error,
            `Could not ${item.requirement.archived ? 'restore' : 'archive'} this requirement.`,
          )}
        </p>
      )}
      <DocumentReview
        search={search}
        onChange={onReviewChange}
        versions={reviewVersions}
        current={item.current_version}
        canActOnPending={canConfirm && !item.requirement.archived}
        attention={
          <>
            {confirm.notice && !noticeInRow && <VersionConfirmNotice notice={confirm.notice} />}
            {item.requirement.archived ? (
              <section
                aria-label="Needs your attention"
                className="rounded-lg border border-border bg-surface/40 px-4 py-3 text-sm text-muted"
              >
                <p className="whitespace-pre-wrap break-words">
                  {dismissalArchiveDescription(item.requirement) ?? 'This requirement is archived.'}
                </p>
                <SuccessorLinks ids={item.requirement.superseded_by} />
              </section>
            ) : (
              <AttentionSurface
                items={
                  search.tab === 'changes'
                    ? [...attention].sort(
                        (a, b) =>
                          Number(b.id === `pending-${reviewed?.version}`) -
                          Number(a.id === `pending-${reviewed?.version}`),
                      )
                    : attention
                }
              />
            )}
            {/* The comparison below shows the words. This says what they reach. */}
            {reviewedEdit && (
              <RequirementEditImpactPreview
                className="mt-4"
                edit={{
                  workspace,
                  id: item.requirement.id,
                  base: reviewedEdit.before.version,
                  candidate: { version: reviewedEdit.after.version },
                  shown: reviewedEdit,
                }}
              />
            )}
          </>
        }
        document={
          <>
            <div className="mt-8">
              {displayed ? (
                <>
                  <SizeNote warnings={pendingSizeWarnings(displayed)} className="mt-0 mb-4" />
                  <RequirementLinks id={item.requirement.id} version={displayed} />
                  <RequirementDocument version={displayed} title={item.requirement.title} />
                </>
              ) : (
                <p className="text-sm text-muted">Nothing has been proposed for this requirement yet.</p>
              )}
            </div>
          </>
        }
        history={
          <>
            {' '}
            <div className="mt-10 space-y-4 border-t border-border pt-8">
              <h3 className="text-xs font-medium text-muted">Delivery &amp; history</h3>
              {/*
          Delivery is task-centric: `serves` sits on the task itself
          (req-task-centric-delivery REQ-1). Blueprints are retained below as the historical
          lens over records planned before the noun was retired, so they stay
          readable without being mislabelled as newly planned work.
        */}
              <Card className="rounded-lg">
                <CardHeader>
                  <CardTitle className="flex items-center gap-2">
                    <span className="flex size-5 items-center justify-center rounded-md bg-primary-soft text-primary">
                      <ListChecks className="size-3" />
                    </span>
                    Delivery
                  </CardTitle>
                  <Badge variant="mono">{servingTasks.length}</Badge>
                </CardHeader>
                <CardContent className="space-y-2">
                  {servingTasks.length === 0 && (
                    <p className="text-sm text-muted">No work has been planned against this requirement yet.</p>
                  )}
                  {servingTasks.map((task) => (
                    <Link
                      key={task.id}
                      to="/w/$workspaceId/tasks/$taskId/full"
                      params={{ workspaceId: workspace, taskId: task.id }}
                      className="flex items-center gap-3 rounded-lg border border-border p-3 transition-colors hover:border-edge hover:bg-surface"
                    >
                      <span className="min-w-0 flex-1">
                        <strong className="block truncate text-sm">{task.title}</strong>
                        <span className="mt-1 flex gap-1.5">
                          <Badge variant="mono">{taskStateLabels[task.state] ?? humanize(task.state)}</Badge>
                        </span>
                      </span>
                      <ArrowRight className="size-4 shrink-0 text-faint" />
                    </Link>
                  ))}
                </CardContent>
              </Card>

              {item.serving_blueprints.length > 0 && (
                <Card className="rounded-lg">
                  <CardHeader>
                    <CardTitle className="flex items-center gap-2">
                      <span className="flex size-5 items-center justify-center rounded-md bg-surface text-muted">
                        <History className="size-3" />
                      </span>
                      Delivery before blueprints retired
                    </CardTitle>
                    <Badge variant="mono">{item.serving_blueprints.length}</Badge>
                  </CardHeader>
                  <CardContent className="space-y-2">
                    {item.serving_blueprints.map(({ task, spec }) => (
                      <Link
                        key={task.id}
                        to="/w/$workspaceId/blueprints/$taskId"
                        params={{ workspaceId: workspace, taskId: task.id }}
                        className="flex items-center gap-3 rounded-lg border border-border p-3 transition-colors hover:border-edge hover:bg-surface"
                      >
                        <span className="min-w-0 flex-1">
                          <strong className="block truncate text-sm">{task.title}</strong>
                          <span className="mt-1 flex gap-1.5">
                            <Badge variant="mono">{taskStateLabels[task.state] ?? humanize(task.state)}</Badge>
                            {spec && (
                              <Badge variant="mono">
                                Plan v{spec.version} {spec.approved ? 'approved' : 'awaiting approval'}
                              </Badge>
                            )}
                          </span>
                        </span>
                        <ArrowRight className="size-4 shrink-0 text-faint" />
                      </Link>
                    ))}
                  </CardContent>
                </Card>
              )}

              {item.planning_sessions.length > 0 && (
                <Card className="rounded-lg">
                  <CardHeader>
                    <CardTitle className="flex items-center gap-2">
                      <span className="flex size-5 items-center justify-center rounded-md bg-primary-soft text-primary">
                        <Sparkles className="size-3" />
                      </span>
                      How this was written
                    </CardTitle>
                    <Badge variant="mono">{item.planning_sessions.length}</Badge>
                  </CardHeader>
                  <CardContent className="space-y-2">
                    {item.planning_sessions.map((session) => (
                      <div key={session.id} className="rounded-md border border-border p-3">
                        <div className="flex flex-wrap items-center gap-2">
                          <strong className="text-sm">{session.title || session.id}</strong>
                          <Badge variant="accent">{sessionGoalLabel(session)}</Badge>
                          {session.model && (
                            <Badge variant="mono" title="The model and effort this conversation ran with">
                              {session.model}
                              {session.effort ? ` · ${session.effort}` : ''}
                            </Badge>
                          )}
                          {session.exploration_output_tokens && (
                            <Badge variant="mono" title="Reading budget for each repository lookup">
                              {session.exploration_output_tokens.toLocaleString()} tokens/call
                            </Badge>
                          )}
                        </div>
                        <div className="mt-2 flex flex-wrap gap-1.5">
                          {Object.entries(session.pinned_revisions ?? {})
                            .sort(([left], [right]) => left.localeCompare(right))
                            .map(([repo, revision]) => (
                              <Badge key={repo} variant="mono" title="The exact code this conversation read">
                                {repo}@{revision.slice(0, 12)}
                              </Badge>
                            ))}
                        </div>
                      </div>
                    ))}
                  </CardContent>
                </Card>
              )}

              <div className="grid gap-4 xl:grid-cols-2">
                <Card className="rounded-lg">
                  <CardHeader>
                    <CardTitle className="flex items-center gap-2">
                      <span className="flex size-5 items-center justify-center rounded-md bg-primary-soft text-primary">
                        <Paperclip className="size-3" />
                      </span>
                      Attached files
                    </CardTitle>
                    <Badge variant="mono">{item.artifacts.length}</Badge>
                  </CardHeader>
                  <CardContent className="space-y-2">
                    {item.artifacts.map((artifact) => (
                      <button
                        type="button"
                        key={`${artifact.id}-${artifact.role}`}
                        onClick={() => void downloadArtifact(workspace, artifact)}
                        className="flex w-full items-center gap-2 rounded-md border border-border p-2 text-left transition-colors hover:border-edge hover:bg-surface"
                      >
                        <Download className="size-3.5 shrink-0 text-primary" />
                        <span className="min-w-0 flex-1 truncate text-xs">{artifact.name}</span>
                        <span className="font-mono text-[11px] text-faint">{artifact.size_bytes} B</span>
                      </button>
                    ))}
                    {canOperate && (
                      <label className="flex cursor-pointer items-center justify-center gap-2 rounded-md border border-dashed border-edge px-3 py-2 text-xs font-medium text-muted transition-colors hover:border-primary/40 hover:bg-surface hover:text-primary">
                        <FileUp className="size-4" /> {upload.isPending ? 'Uploading…' : 'Attach context'}
                        <input
                          className="hidden"
                          type="file"
                          disabled={upload.isPending}
                          onChange={(event) => {
                            const file = event.target.files?.[0]
                            if (file) upload.mutate(file)
                            event.currentTarget.value = ''
                          }}
                        />
                      </label>
                    )}
                    {upload.error && (
                      <p className="text-xs text-failure">
                        {errorMessage(upload.error, 'Could not attach that file.')}
                      </p>
                    )}
                  </CardContent>
                </Card>
                <Card className="rounded-lg">
                  <CardHeader>
                    <CardTitle className="flex items-center gap-2">
                      <span className="flex size-5 items-center justify-center rounded-md bg-surface text-muted">
                        <Clock className="size-3" />
                      </span>
                      Activity
                    </CardTitle>
                    {history.total !== undefined && <Badge variant="mono">{history.total}</Badge>}
                  </CardHeader>
                  <CardContent>
                    {routineDeliveries.length > 0 && (
                      <section aria-label="Delivery activity" className="mb-4 space-y-2">
                        <p className="text-xs font-medium text-muted">Delivery activity</p>
                        <ul className="space-y-2">
                          {routineDeliveries.map((delivery) => (
                            <li key={`${delivery.task_id}-${delivery.at}`} className="flex items-start gap-2 text-xs">
                              <span className="mt-1.5 size-1.5 shrink-0 rounded-full bg-edge" />
                              <span className="min-w-0 flex-1">
                                <Link
                                  to="/w/$workspaceId/tasks/$taskId"
                                  params={{ workspaceId: workspace, taskId: delivery.task_id }}
                                  className="font-medium hover:underline"
                                >
                                  {delivery.label}
                                </Link>
                                <span className="block text-[11px] text-faint">
                                  Delivered {formatDate(delivery.at)}
                                </span>
                                {delivery.follow_up && (
                                  <Link
                                    to="/w/$workspaceId/tasks/$taskId"
                                    params={{ workspaceId: workspace, taskId: delivery.follow_up.task_id }}
                                    className="block text-[11px] font-medium text-primary hover:underline"
                                  >
                                    Follow-up: {delivery.follow_up.title}
                                  </Link>
                                )}
                              </span>
                            </li>
                          ))}
                        </ul>
                      </section>
                    )}
                    <DocumentEventsStatus history={history} />
                    {history.loaded && history.events.length === 0 && routineDeliveries.length === 0 && (
                      <p className="text-sm text-muted">Activity appears as planning and delivery advance.</p>
                    )}
                    {history.events.length > 0 && (
                      <details>
                        <summary className="cursor-pointer text-sm font-medium">Technical activity</summary>
                        <ol className="mt-3 space-y-3">
                          {history.events.map((event) => (
                            <li key={`${event.id}-${event.kind}`} className="flex gap-2 text-xs">
                              <span className="mt-1.5 size-1.5 shrink-0 rounded-full bg-edge" />
                              <span className="min-w-0 flex-1">
                                <strong className="font-medium">{eventLabel(event)}</strong>
                                <span className="mt-0.5 flex items-center gap-2">
                                  <time className="text-[11px] text-faint">{formatDate(event.at)}</time>
                                  {event.payload?.backfilled === true && <Badge variant="mono">Backfilled</Badge>}
                                </span>
                              </span>
                            </li>
                          ))}
                        </ol>
                        <MoreDocumentEvents history={history} />
                      </details>
                    )}
                  </CardContent>
                </Card>
              </div>
            </div>
          </>
        }
        changeBesideText={(base, target) => {
          const before = reviewVersions.find((version) => version.version === base)
          const after = reviewVersions.find((version) => version.version === target)
          return after && placementChanged(before, after) ? (
            <RequirementPlacementChange before={before} after={after} />
          ) : null
        }}
        loading={versionsLoading}
        documentReady={documentReady}
        error={versionsError ? errorMessage(versionsError, 'Could not load version history.') : undefined}
      />
    </div>
  )
}

function systemDesignSubject(designs: SystemDesignSummary[], id?: string) {
  if (!id) return { title: 'its subject design document' }
  return { title: designs.find((item) => item.document.id === id)?.document.title ?? id }
}

function CheckpointContextOffer({
  requirementId,
  requirementTitle,
  onClose,
}: {
  requirementId: string
  requirementTitle: string
  onClose: () => void
}) {
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const [selected, setSelected] = useState<string[]>([])
  const candidates = useQuery({
    queryKey: ['checkpoint-context-candidates', workspace, requirementId],
    queryFn: () => fetchCheckpointContextCandidates(workspace, requirementId),
  })
  useEffect(() => {
    if (candidates.data)
      setSelected((current) => current.filter((id) => candidates.data.some((task) => task.id === id)))
  }, [candidates.data])
  const attach = useMutation({
    mutationFn: async () => {
      const results = await Promise.allSettled(
        selected.map((taskId) =>
          updateTaskContext(workspace, taskId, { add: { requirement_ids: [requirementId] }, remove: {} }),
        ),
      )
      const failed = results.filter((result) => result.status === 'rejected')
      if (failed.length > 0) throw new Error(`Could not attach context to ${failed.length} selected task(s).`)
    },
    // Bind the refresh to the workspace and selection the operator acted on,
    // so a completion after a workspace switch never refreshes the new one.
    onMutate: () => ({ workspace, taskIds: [...selected] }),
    onSettled: async (_data, _error, _variables, started) => {
      const scope = started ?? { workspace, taskIds: selected }
      await Promise.all([
        client.invalidateQueries({ queryKey: ['checkpoint-context-candidates', scope.workspace, requirementId] }),
        client.invalidateQueries({ queryKey: ['activity'] }),
        ...scope.taskIds.map((taskId) =>
          client.invalidateQueries({ queryKey: taskDetailQueryKey(scope.workspace, taskId) }),
        ),
      ])
    },
    onSuccess: onClose,
  })
  if (candidates.isLoading) return null
  if (candidates.error)
    return (
      <Dialog label="Attach confirmed requirement" onClose={onClose}>
        <div className="space-y-4 px-5 py-4">
          <h2 className="font-semibold">Requirement confirmed</h2>
          <p className="text-sm text-failure">Could not check checkpoint-paused tasks for missing context.</p>
          <div className="flex justify-end">
            <Button variant="secondary" onClick={onClose}>
              Dismiss
            </Button>
          </div>
        </div>
      </Dialog>
    )
  if (!candidates.data?.length) return null
  return (
    <Dialog label="Attach confirmed requirement" onClose={() => !attach.isPending && onClose()}>
      <div className="border-b border-border px-5 py-4">
        <h2 className="font-semibold">Attach this requirement to paused tasks?</h2>
        <p className="mt-1 text-sm leading-6 text-muted">
          {requirementTitle} was confirmed. These tasks are paused at an operator checkpoint and cannot see it yet.
        </p>
      </div>
      <div className="space-y-4 px-5 py-4">
        <div className="space-y-2">
          {candidates.data.map((task: CheckpointContextCandidate) => (
            <label key={task.id} className="flex cursor-pointer items-start gap-2 rounded border border-border p-3">
              <input
                type="checkbox"
                className="mt-0.5 size-4 accent-primary"
                checked={selected.includes(task.id)}
                onChange={(event) =>
                  setSelected((current) =>
                    event.target.checked ? [...current, task.id] : current.filter((id) => id !== task.id),
                  )
                }
              />
              <span className="min-w-0 text-sm">
                <span className="block font-medium">{task.title}</span>
                <span className="font-mono text-xs text-faint">{task.id}</span>
              </span>
            </label>
          ))}
        </div>
        {attach.error && <p className="text-sm text-failure">{String(attach.error)}</p>}
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose} disabled={attach.isPending}>
            Dismiss
          </Button>
          <Button onClick={() => attach.mutate()} disabled={selected.length === 0 || attach.isPending}>
            {attach.isPending ? 'Attaching…' : `Attach to ${selected.length} task${selected.length === 1 ? '' : 's'}`}
          </Button>
        </div>
      </div>
    </Dialog>
  )
}

function RequirementDerivationNotice({
  derivation,
  documents,
}: {
  derivation: RequirementDerivation
  documents: ReferenceDocument[]
}) {
  const source = documents.find((document) => document.id === derivation.document_id)
  const anchor = `reference-${derivation.document_id}-v${derivation.version}`
  return (
    <span className="block" title="The exact saved source this proposal was written from.">
      Source:{' '}
      <a className="font-medium text-primary underline-offset-2 hover:underline" href={`#${anchor}`}>
        {source?.name ?? derivation.document_id} · version {derivation.version}
      </a>{' '}
      · section {derivation.section_anchor}
    </span>
  )
}

function documentGlobalByID(id: string) {
  return window.document.getElementById(id)
}

function RequirementDocument({ version, title }: { version: RequirementVersion; title?: string }) {
  const body = withoutLeadingTitle(stripStatementsFence(version.content), title)
  return (
    <div className="space-y-8">
      {body && <MarkdownProse>{body}</MarkdownProse>}
      {version.statements.length > 0 && (
        <section aria-label="Requirement statements">
          <h3 className="flex items-center gap-1.5 text-xs font-medium text-muted">
            <ListChecks className="size-3.5" /> What this requires
          </h3>
          <ol className="mt-4 space-y-3">
            {version.statements.map((statement, index) => (
              <li
                key={statement.id}
                id={statement.id.toLowerCase()}
                className="scroll-mt-6 overflow-hidden rounded-lg border border-border bg-card transition-colors hover:border-edge"
              >
                <div className="flex gap-3 p-4">
                  <a
                    href={`#${statement.id.toLowerCase()}`}
                    aria-label={`Link to ${statement.id}`}
                    className="mt-0.5 flex size-6 shrink-0 items-center justify-center rounded-full bg-raised text-xs tabular-nums font-semibold text-primary"
                    title={statement.id}
                  >
                    {index + 1}
                  </a>
                  <div className="min-w-0 flex-1">
                    <p className="text-sm leading-6">{statement.statement}</p>
                    {statement.user_story && (
                      <p className="mt-3 border-l-2 border-edge pl-3 text-xs leading-5 text-muted italic">
                        As {statement.user_story.as_a}, I want {statement.user_story.i_want}, so that{' '}
                        {statement.user_story.so_that}.
                      </p>
                    )}
                  </div>
                </div>
                {(statement.acceptance_criteria?.length ?? 0) > 0 && (
                  <div className="border-t border-border bg-surface/40 px-4 py-3">
                    <h4 id={`${statement.id.toLowerCase()}-criteria`} className="text-xs font-medium text-muted">
                      Acceptance criteria
                    </h4>
                    <ol aria-labelledby={`${statement.id.toLowerCase()}-criteria`} className="mt-2.5 space-y-2.5">
                      {statement.acceptance_criteria?.map((criterion) => (
                        <li
                          key={criterion.id}
                          id={criterion.id.toLowerCase()}
                          className="scroll-mt-6 flex items-start gap-3 text-xs"
                        >
                          <a
                            href={`#${criterion.id.toLowerCase()}`}
                            aria-label={`Link to ${criterion.id}`}
                            className="flex h-5 min-w-18 shrink-0 items-center justify-center rounded-full border border-border px-2 whitespace-nowrap tabular-nums text-[11px] font-semibold text-muted hover:border-primary hover:text-primary"
                            title={criterion.id}
                          >
                            {criterion.id}
                          </a>
                          <span className="min-w-0 flex-1 leading-5">{criterion.statement}</span>
                        </li>
                      ))}
                    </ol>
                  </div>
                )}
              </li>
            ))}
          </ol>
        </section>
      )}
    </div>
  )
}

function stripStatementsFence(content: string) {
  return content.replace(/\n?```conveyor:requirements[\s\S]*?```\n?/g, '\n').trim()
}

function eventLabel(event: TaskEvent) {
  const labels: Record<string, string> = {
    'requirement.created': 'Requirement created',
    'requirement.version_proposed': 'Revision proposed',
    'requirement.version_confirmed': 'Revision confirmed',
    'requirement.version_retired': 'Revision superseded',
    'requirement.version_dismissed': 'Revision dismissed',
    'requirement.archived': 'Requirement archived',
    'requirement.restored': 'Requirement restored',
    'merge.confirmed': 'Delivery merged',
    'merge.reconciled': 'Merged delivery reconciled',
  }
  return labels[event.kind] ?? humanize(event.kind.replaceAll('.', ' '))
}

function humanize(value: string) {
  const text = value.replaceAll('_', ' ').trim()
  return text ? text[0].toUpperCase() + text.slice(1) : 'Unknown'
}

function EmptyMessage({ children, tone = 'muted' }: { children: string; tone?: 'muted' | 'failure' }) {
  return (
    <p
      className={`mt-8 rounded-md border border-border p-4 text-sm ${tone === 'failure' ? 'text-failure' : 'text-muted'}`}
    >
      {children}
    </p>
  )
}

function formatDate(value: string) {
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(value))
}
