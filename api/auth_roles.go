package api

import (
	"slices"

	lhgroup "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn"
)

// roleRule is one rule of a ClusterRole: the verbs it allows on the resources
// of one API group.
type roleRule struct {
	group     string
	resources []string
	verbs     []string
}

// shippedRole is a ClusterRole the Longhorn chart installs to grant access to
// the REST API. The chart carries a copy of the rules, which the permission
// document prints; the rules here are the ones the tests hold against the
// route declarations.
type shippedRole struct {
	name  string
	rules []roleRule
	// notes is what the permission document tells an administrator about
	// the role before its rules.
	notes string
}

// allows reports whether the role grants the verb on the resource. A role
// says nothing about namespaces: its binding decides where it applies.
func (r shippedRole) allows(verb, group, resource string) bool {
	return slices.ContainsFunc(r.rules, func(rule roleRule) bool {
		return rule.group == group && slices.Contains(rule.resources, resource) && slices.Contains(rule.verbs, verb)
	})
}

var (
	readVerbs = []string{"get", "list", "watch"}
	// objectVerbs act on one object, so a check with one of them and no
	// object name asks for the permission on every object.
	objectVerbs = []string{"get", "update", "delete"}
)

// viewRules lets a caller read everything the API serves. A resource is
// granted all three read verbs, also where the API asks for fewer.
var viewRules = []roleRule{
	{
		group: lhgroup.GroupName,
		resources: []string{
			"backingimages", "backupbackingimages", "backups", "backuptargets", "backupvolumes", "engineimages",
			"instancemanagers", "nodes", "orphans", "recurringjobs", "settings", "shardgroups", "shards",
			"snapshotgroups", "snapshots", "supportbundles", "systembackups", "systemrestores",
			"volumeattachments", "volumes",
		},
		verbs: readVerbs,
	},
	{group: "", resources: []string{"events"}, verbs: readVerbs},
}

// longhornViewRole reads every Longhorn object the API exposes and the events
// of the Longhorn namespace. It cannot download a support bundle, which also
// needs "delete".
var longhornViewRole = shippedRole{name: "longhorn-view", rules: viewRules, notes: longhornViewNotes}

// longhornEditRole may call every endpoint: what longhornViewRole reads, every
// write the routes declare, and the objects of Kubernetes itself that the
// endpoints read or write for their caller.
var longhornEditRole = shippedRole{name: "longhorn-edit", notes: longhornEditNotes, rules: slices.Concat(viewRules, []roleRule{
	{
		group:     lhgroup.GroupName,
		resources: []string{"backingimages", "backuptargets", "recurringjobs", "volumes"},
		verbs:     []string{"create", "update", "delete"},
	},
	{
		group: lhgroup.GroupName,
		resources: []string{
			"backupbackingimages", "backups", "engineimages", "snapshotgroups", "snapshots", "supportbundles",
			"systembackups", "systemrestores",
		},
		verbs: []string{"create", "delete"},
	},
	{
		group:     lhgroup.GroupName,
		resources: []string{"backupvolumes", "nodes", "replicas"},
		verbs:     []string{"update", "delete"},
	},
	{group: lhgroup.GroupName, resources: []string{"settings", "volumeattachments"}, verbs: []string{"update"}},
	{group: lhgroup.GroupName, resources: []string{"orphans"}, verbs: []string{"delete"}},
	{group: "", resources: []string{"secrets"}, verbs: []string{"get"}},
	{group: "", resources: []string{"persistentvolumes", "persistentvolumeclaims"}, verbs: []string{"create", "update"}},
})}

// shippedRoles are the roles of the permission document, in its order.
var shippedRoles = []shippedRole{longhornViewRole, longhornEditRole}
