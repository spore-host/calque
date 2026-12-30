package calquetags

import (
	"errors"
	"fmt"

	"github.com/spore-host/libs/tags"
)

// Kind names a type of resource calque finds by one of its fixed names, for
// a NotCalquesError.
type Kind string

// The kinds calque finds by name before it uses them.
const (
	KindRole            Kind = "IAM role"
	KindInstanceProfile Kind = "IAM instance profile"
	KindQueue           Kind = "SQS queue"
	KindSecurityGroup   Kind = "security group"
)

// ErrNotCalques is what every *NotCalquesError wraps: errors.Is(err,
// ErrNotCalques) says calque refused a resource that has one of its names but
// is not tagged as its own.
var ErrNotCalques = errors.New("not calque's")

// NotCalquesError is calque's refusal of a resource it found by one of its
// fixed names (calque-pool-worker, calque-pool-<model>, calque-nfs-sg, ...)
// that is not tagged spore-host:managed-by=calque. A name alone does not make
// a resource calque's (calque#230): calque does not tag it, use it or delete
// it, and the command that found it stops (calque#266).
type NotCalquesError struct {
	Kind Kind
	// Name is the resource's name.
	Name string
	// ID is what the tagging command for it takes, when that is not Name: a
	// queue's URL, a security group's ID.
	ID string
	// Owner is the tool its spore-host:managed-by names, or "" when it has
	// none.
	Owner string
	// SpawnLegacy says it carries spawn's legacy spawn:managed=true, which a
	// calque before calque#227 left as the only ownership tag on its roles.
	SpawnLegacy bool
}

func (e *NotCalquesError) Unwrap() error { return ErrNotCalques }

func (e *NotCalquesError) Error() string {
	what := string(e.Kind) + " " + e.Name
	if e.ID != "" && e.ID != e.Name {
		what += " (" + e.ID + ")"
	}
	if e.Owner != "" {
		return fmt.Sprintf("%s is tagged %s=%s: it is %s's, not calque's. calque has not changed it and will not use or delete it. "+
			"calque's names are fixed, so this command cannot run in this account until the name clash is resolved",
			what, tags.ManagedBy, e.Owner, e.Owner)
	}
	legacy := ""
	if e.SpawnLegacy {
		legacy = " (it carries only spawn's legacy spawn:* tags)"
	}
	return fmt.Sprintf("%s has calque's name but no %s tag%s, so calque cannot tell that it is calque's, and will not tag, use or "+
		"delete it (a name alone no longer makes a resource calque's, calque#230). If you have checked that it is calque's, "+
		"tag it by hand: %s. Otherwise delete it", what, tags.ManagedBy, legacy, e.tagCommand())
}

// tagCommand is the AWS CLI command that tags the resource as calque's.
func (e *NotCalquesError) tagCommand() string {
	id := e.ID
	if id == "" {
		id = e.Name
	}
	kv := "Key=" + tags.ManagedBy + ",Value=" + string(tags.ToolCalque)
	switch e.Kind {
	case KindRole:
		return "aws iam tag-role --role-name " + id + " --tags " + kv
	case KindInstanceProfile:
		return "aws iam tag-instance-profile --instance-profile-name " + id + " --tags " + kv
	case KindQueue:
		return "aws sqs tag-queue --queue-url " + id + " --tags " + tags.ManagedBy + "=" + string(tags.ToolCalque)
	case KindSecurityGroup:
		return "aws ec2 create-tags --resources " + id + " --tags " + kv
	}
	return "tag it " + tags.ManagedBy + "=" + string(tags.ToolCalque)
}

// CheckOwned returns nil when have, the tags of the kind resource name (id
// as NotCalquesError.ID), say spore-host:managed-by=calque, and a
// *NotCalquesError otherwise: when they name another tool, and when they name
// none. Only the tag decides; the name, calque:managed and spawn's legacy
// spawn:managed=true do not.
func CheckOwned(kind Kind, name, id string, have map[string]string) error {
	if tags.IsManagedBy(have, tags.ToolCalque) {
		return nil
	}
	return &NotCalquesError{Kind: kind, Name: name, ID: id, Owner: have[tags.ManagedBy], SpawnLegacy: have["spawn:managed"] == "true"}
}
