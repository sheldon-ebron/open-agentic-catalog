import { auditActionIds } from "../api/audit-actions.generated";

type AuditAction = (typeof auditActionIds)[number];

export const commonAuditActivities = [
  ["resource.created", "Resource created"],
  ["resource.deleted", "Resource deleted"],
  ["catalog_listing.created", "Listing created"],
  ["catalog_listing.revised", "Listing revised"],
  ["listing_release.published", "Release published"],
  ["publication.activated", "Discovery snapshot activated"],
  ["identity.role_assignment.granted", "Named-template access granted"],
  ["identity.role_assignment.revoked", "Named-template access revoked"],
  ["authorization.assignment.granted", "Role or group access assigned"],
  ["authorization.assignment.revoked", "Role or group access revoked"],
  ["authorization.role.created", "Role definition created"],
  ["authorization.role.updated", "Role definition updated"],
  ["authorization.role.archived", "Role definition archived"],
  ["authorization.group.created", "Group created"],
  ["authorization.group.updated", "Group updated"],
  ["authorization.group.suspended", "Group suspended"],
  ["authorization.group.reactivated", "Group reactivated"],
  ["authorization.group.archived", "Group archived"],
  ["authorization.group_member.added", "Group member added"],
  ["authorization.group_member.revoked", "Group member revoked"],
  ["identity.membership.suspended", "Member suspended"],
  ["identity.membership.reactivated", "Member reactivated"],
  ["identity.membership.offboarded", "Member offboarded"],
  ["tenant.settings.changed", "Tenant settings changed"],
  ["feedback.created", "Feedback submitted"],
  ["feedback.edit", "Feedback edited"],
  ["feedback.address", "Feedback addressed"],
  ["feedback.reopen", "Feedback reopened"],
  ["feedback.withdraw", "Feedback withdrawn"],
  ["feedback.remove", "Feedback removed"],
  ["rating.submit", "Rating submitted"],
  ["rating.withdraw", "Rating withdrawn"],
  ["rating.remove", "Rating removed"],
  ["rating.permit", "New rating permitted"],
  ["rating.sharing", "Rating sharing changed"],
  ["audit.events_read", "Audit events read"],
  ["audit.exported", "Audit exported"],
] as const satisfies readonly (readonly [AuditAction, string])[];

const knownActions = new Set<string>(auditActionIds);
const commonLabels = new Map<string, string>(commonAuditActivities);

export function isKnownAuditAction(action: string) {
  return knownActions.has(action);
}

export function auditActionLabel(action: string) {
  return commonLabels.get(action) ?? action.replace(/[._]/g, " ");
}

const workflowGroups = new Map(
  Object.entries({
    audit: "Audit and evidence",
    evidence: "Audit and evidence",
    authorization: "Access and tenant administration",
    identity: "Access and tenant administration",
    namespace: "Access and tenant administration",
    tenant: "Access and tenant administration",
    catalog_listing: "Authoring and review",
    resource: "Authoring and review",
    resource_version: "Authoring and review",
    review_submission: "Authoring and review",
    version_revision: "Authoring and review",
    collection: "Collections, personal activity and feedback",
    feedback: "Collections, personal activity and feedback",
    personal: "Collections, personal activity and feedback",
    rating: "Collections, personal activity and feedback",
    federation: "Federation",
    observation: "Federation",
    source: "Federation",
    idempotency: "Jobs and operations",
    job: "Jobs and operations",
    repair: "Jobs and operations",
    semantic: "Jobs and operations",
    listing_release: "Publication",
    publication: "Publication",
    publisher: "Publication",
    webhook: "Webhooks",
  }),
);

function normalize(text: string) {
  return text
    .toLowerCase()
    .replace(/[._\s]+/g, " ")
    .trim();
}

type Activity = { id: string; label: string; searchText: string };

const activities = new Map<string, Activity[]>();
for (const id of [
  ...commonLabels.keys(),
  ...auditActionIds.filter((id) => !commonLabels.has(id)),
]) {
  const prefix = id.slice(0, id.indexOf("."));
  const workflow = workflowGroups.get(prefix) ?? "More activities";
  const group = commonLabels.has(id) ? "Common activities" : workflow;
  const label = auditActionLabel(id);
  const activity = {
    id,
    label,
    searchText: normalize(`${label} ${id} ${group} ${workflow}`),
  };
  if (!activities.has(group)) activities.set(group, []);
  activities.get(group)!.push(activity);
}

export function findAuditActivities(query: string, selected: string) {
  const terms = normalize(query).split(" ");
  let hasMatches = false;
  const groups = Array.from(activities, ([label, options]) => ({
    label,
    options: options.filter(({ id, searchText }) => {
      const match = terms.every((term) => searchText.includes(term));
      hasMatches ||= match;
      return match || id === selected;
    }),
  })).filter(({ options }) => options.length > 0);
  return { groups, hasMatches };
}
