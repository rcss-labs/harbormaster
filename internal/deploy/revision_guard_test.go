package deploy_test

import (
	"errors"
	"testing"

	"github.com/rcss-labs/harbormaster/internal/authz"
	"github.com/rcss-labs/harbormaster/internal/deploy"
)

// A revision that already exists (registered by an admin or by Terraform) may carry things a non-admin may
// not put in a draft. Deploying it must pass the same rules as a draft, or "deploy revision N" is a way
// around them.
func TestExistingRevision_NonAdminHeldToDraftRules(t *testing.T) {
	firstContainer := func(draft deploy.Definition) map[string]any {
		return draft["containerDefinitions"].([]any)[0].(map[string]any)
	}
	cases := map[string]struct {
		change  func(draft deploy.Definition)
		message string
	}{
		"other task role": {
			change:  func(d deploy.Definition) { d["taskRoleArn"] = "arn:aws:iam::111111111111:role/admin-task" },
			message: "Changing roles needs a global admin",
		},
		"other execution role": {
			change:  func(d deploy.Definition) { d["executionRoleArn"] = "arn:aws:iam::111111111111:role/other-execution" },
			message: "Changing roles needs a global admin",
		},
		"secret from another account": {
			change: func(d deploy.Definition) {
				firstContainer(d)["secrets"] = []any{map[string]any{
					"name": "FOREIGN", "valueFrom": "arn:aws:secretsmanager:us-east-1:999999999999:secret:someone-else/key",
				}}
			},
		},
		"added Linux capability": {
			change: func(d deploy.Definition) {
				firstContainer(d)["linuxParameters"] = map[string]any{"capabilities": map[string]any{"add": []any{"SYS_PTRACE"}}}
			},
			message: "Adding Linux capabilities needs a global admin",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			draft := draftFromDeployed(t, h, "payments-api:1.18.3")
			tc.change(draft)
			if _, err := h.svc.Register(t.Context(), h.sam, paymentsKey, deploy.RegisterInput{BaseRevision: 42, Definition: draft}); err != nil {
				t.Fatalf("admin Register = %v", err)
			}
			deployer := subjectWith(t, h, paymentsKey, authz.Deploy)
			before := h.fake.Calls()["UpdateService"]

			requireRefused := func(err error) {
				t.Helper()
				var validation *deploy.ValidationError
				if !errors.As(err, &validation) {
					t.Fatalf("err = %v, want a ValidationError", err)
				}
				if tc.message != "" && validation.Message != tc.message {
					t.Fatalf("message = %q, want %q", validation.Message, tc.message)
				}
				if h.fake.Calls()["UpdateService"] != before {
					t.Fatal("UpdateService was called for a refused revision")
				}
			}
			_, err := h.svc.Deploy(t.Context(), deployer, paymentsKey, 43, false)
			requireRefused(err)

			cs := baseChangeSet(t, h, paymentsKey)
			cs.TaskDefinition = &deploy.TaskDefinitionChange{Revision: 43}
			_, err = h.svc.ApplyChangeSet(t.Context(), deployer, paymentsKey, cs)
			requireRefused(err)

			if _, err := h.svc.Deploy(t.Context(), h.sam, paymentsKey, 43, false); err != nil {
				t.Fatalf("admin Deploy = %v, want nil", err)
			}
		})
	}
}

// Rolling back to an older revision that differs only in what a non-admin may change stays allowed.
func TestExistingRevision_NonAdminMayDeployOrdinaryRevision(t *testing.T) {
	h := newHarness(t)
	draft := draftFromDeployed(t, h, "payments-api:1.18.4")
	if _, err := h.svc.Register(t.Context(), h.sam, paymentsKey, deploy.RegisterInput{BaseRevision: 42, Definition: draft}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Deploy(t.Context(), subjectWith(t, h, paymentsKey, authz.Deploy), paymentsKey, 43, false); err != nil {
		t.Fatalf("Deploy = %v, want nil", err)
	}
}
