package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"github.com/rcss-labs/harbormaster/internal/authz"
	"github.com/rcss-labs/harbormaster/internal/model"
)

// ValidationError is a user-correctable problem with a task definition draft; the API maps it to 422 "invalid".
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// Prepare validates a draft and returns the request that is safe to send to AWS.
//
// Security: the rules run on the canonical form of the request that will actually be sent
// (the draft after encoding/json decoded it into the SDK struct), never on the submitted map.
// encoding/json matches keys case-insensitively and the last one wins, so a rule that reads
// the map's exact keys can be bypassed with `taskrolearn`. Drafts holding case-folded
// duplicate keys, or keys no request field matches, are rejected up front as well.
// Numeric cpu/memory in the draft are rewritten as decimal strings, the form AWS expects.
func Prepare(base, draft Definition, admin bool, accountID string, tags []ecstypes.Tag) (*ecs.RegisterTaskDefinitionInput, error) {
	if err := checkFoldedKeys(map[string]any(draft), reflect.TypeOf(ecs.RegisterTaskDefinitionInput{}), ""); err != nil {
		return nil, err
	}
	for _, key := range []string{"cpu", "memory"} {
		if err := normalizeSizeField(draft, key); err != nil {
			return nil, err
		}
	}
	input, err := decodeDefinition(draft, tags, true)
	if err != nil {
		return nil, invalidDecode(err)
	}
	canonical, err := canonicalDefinition(input)
	if err != nil {
		return nil, invalid("Task definition JSON is invalid: %s", err)
	}
	if err := validateCanonical(base, canonical, admin, accountID); err != nil {
		return nil, err
	}
	return input, nil
}

// invalidDecode turns a decode failure into the user-facing message, naming unknown keys.
func invalidDecode(err error) error {
	const unknownPrefix = "decode definition: json: unknown field "
	if text := err.Error(); strings.HasPrefix(text, unknownPrefix) {
		return invalid("Task definition JSON is invalid: unknown key %s", strings.TrimPrefix(text, unknownPrefix))
	}
	return invalid("Task definition JSON is invalid: %s", strings.TrimPrefix(err.Error(), "decode definition: json: "))
}

// validateCanonical applies the business rules to a canonical draft.
func validateCanonical(base, draft Definition, admin bool, accountID string) error {
	containers, _ := draft["containerDefinitions"].([]any)
	if len(containers) == 0 {
		return invalid("Task definition JSON is invalid: containerDefinitions is required")
	}
	for i, entry := range containers {
		container, _ := entry.(map[string]any)
		name, _ := container["name"].(string)
		image, _ := container["image"].(string)
		if name == "" || image == "" {
			return invalid("Task definition JSON is invalid: containerDefinitions[%d] needs a name and an image", i)
		}
	}
	if name := duplicateContainerName(containers); name != "" {
		return invalid("Task definition JSON is invalid: container name %q is used more than once", name)
	}

	if draft["family"] != base["family"] {
		return invalid("Use Terraform to create a new family")
	}

	if !hasEssentialContainer(containers) {
		return invalid("At least one container must be essential")
	}

	if err := validateFargateSize(draft); err != nil {
		return err
	}

	if admin {
		return nil
	}
	return validateNonAdminChanges(base, draft, accountID)
}

// validateNonAdminChanges holds what a non-admin may not change relative to the deployed definition: roles,
// what the execution role fetches, host access, secrets and log destinations. It applies to a new draft and
// to an existing revision alike, since either becomes what the service runs.
func validateNonAdminChanges(base, draft Definition, accountID string) error {
	if draft["taskRoleArn"] != base["taskRoleArn"] || draft["executionRoleArn"] != base["executionRoleArn"] {
		return invalid("Changing roles needs a global admin")
	}
	if err := validateExecutionFetches(base, draft); err != nil {
		return err
	}
	if err := validateHostEscalations(base, draft); err != nil {
		return err
	}
	if err := validateSecrets(base, draft, accountID); err != nil {
		return err
	}
	return validateLogDestinations(base, draft)
}

const logDestinationMessage = "Changing where a container's logs go needs a global admin"

// logSetup is one container's name, log driver and options as sent to ECS.
type logSetup struct {
	container string
	driver    string
	options   map[string]any
}

func logSetups(def Definition) []logSetup {
	var setups []logSetup
	containers, _ := def["containerDefinitions"].([]any)
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		logConfig, _ := container["logConfiguration"].(map[string]any)
		if logConfig == nil {
			continue
		}
		name, _ := container["name"].(string)
		driver, _ := logConfig["logDriver"].(string)
		options, _ := logConfig["options"].(map[string]any)
		setups = append(setups, logSetup{container: name, driver: driver, options: options})
	}
	return setups
}

// awslogsDestination is where Harbormaster reads one container's logs: it scopes every read to
// <awslogs-stream-prefix>/<container name>/ inside the group and region. A missing region is the
// region the service runs in, the same default the log view applies; base and draft belong to the
// same service, so a missing region on both sides compares equal.
type awslogsDestination struct{ container, group, region, streamPrefix string }

func awslogsDestinationOf(setup logSetup) awslogsDestination {
	group, _ := setup.options["awslogs-group"].(string)
	region, _ := setup.options["awslogs-region"].(string)
	prefix, _ := setup.options["awslogs-stream-prefix"].(string)
	return awslogsDestination{container: setup.container, group: group, region: region, streamPrefix: prefix}
}

// hasFoldedLogKey reports whether options holds two keys that differ only in letter case, or a
// key that spells awslogs-group/-region/-stream-prefix in a non-exact case. Harbormaster reads the exact
// spelling, so either could hide a different destination from the check.
func hasFoldedLogKey(options map[string]any) bool {
	seen := map[string]bool{}
	for key := range options {
		folded := strings.ToLower(key)
		if seen[folded] {
			return true
		}
		seen[folded] = true
		if (folded == "awslogs-group" || folded == "awslogs-region" || folded == "awslogs-stream-prefix") && key != folded {
			return true
		}
	}
	return false
}

// validateLogDestinations lets a non-admin keep or remove log configuration but not redirect it:
// a draft container must use a driver the base already uses; awslogs containers must keep one of
// the base's (container name, group, region, stream prefix) tuples, since logs are read by that prefix; any other driver must keep the exact options (secretOptions
// are checked with the secrets) of a base container with that driver, the stricter simple rule.
func validateLogDestinations(base, draft Definition) error {
	baseDrivers := map[string]bool{}
	baseDestinations := map[awslogsDestination]bool{}
	var baseOthers []logSetup
	for _, setup := range logSetups(base) {
		baseDrivers[setup.driver] = true
		if setup.driver == "awslogs" {
			baseDestinations[awslogsDestinationOf(setup)] = true
		} else {
			baseOthers = append(baseOthers, setup)
		}
	}
	for _, setup := range logSetups(draft) {
		if !baseDrivers[setup.driver] || hasFoldedLogKey(setup.options) {
			return invalid("%s", logDestinationMessage)
		}
		if setup.driver == "awslogs" {
			if !baseDestinations[awslogsDestinationOf(setup)] {
				return invalid("%s", logDestinationMessage)
			}
			continue
		}
		matched := len(setup.options) == 0
		for _, existing := range baseOthers {
			if existing.driver == setup.driver && reflect.DeepEqual(existing.options, setup.options) {
				matched = true
			}
		}
		if !matched {
			return invalid("%s", logDestinationMessage)
		}
	}
	return nil
}

// hasEssentialContainer treats a missing "essential" as true, the ECS default.
func hasEssentialContainer(containers []any) bool {
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		if essential, set := container["essential"].(bool); !set || essential {
			return true
		}
	}
	return false
}

// normalizeSizeField rewrites a numeric cpu/memory value as its decimal string.
// A non-integral number is rejected rather than truncated.
func normalizeSizeField(def Definition, key string) error {
	switch value := def[key].(type) {
	case float64:
		if value != math.Trunc(value) || math.IsInf(value, 0) {
			return invalid("Task definition JSON is invalid: %s must be a whole number", key)
		}
		def[key] = strconv.FormatInt(int64(value), 10)
	case int:
		def[key] = strconv.Itoa(value)
	case int64:
		def[key] = strconv.FormatInt(value, 10)
	case json.Number:
		def[key] = value.String()
	}
	return nil
}

// validateFargateSize applies only when FARGATE is requested and both task-level sizes are set
// as plain integers; ECS itself rejects a missing size or a vCPU/GB spelling.
func validateFargateSize(draft Definition) error {
	compatibilities, _ := draft["requiresCompatibilities"].([]any)
	fargate := false
	for _, entry := range compatibilities {
		if entry == "FARGATE" {
			fargate = true
		}
	}
	if !fargate {
		return nil
	}
	cpuText, cpuSet := draft["cpu"].(string)
	memoryText, memorySet := draft["memory"].(string)
	if !cpuSet || !memorySet {
		return nil
	}
	cpu, cpuErr := strconv.Atoi(cpuText)
	memory, memoryErr := strconv.Atoi(memoryText)
	if cpuErr != nil || memoryErr != nil {
		return nil
	}
	if !FargateValid(cpu, memory) {
		return invalid("%d CPU with %d MiB is not a valid Fargate combination", cpu, memory)
	}
	return nil
}

// fargateSizes is the AWS table of task CPU units to allowed memory (MiB).
var fargateSizes = map[int][]int{
	256:   {512, 1024, 2048},
	512:   stepped(1024, 4096, 1024),
	1024:  stepped(2048, 8192, 1024),
	2048:  stepped(4096, 16384, 1024),
	4096:  stepped(8192, 30720, 1024),
	8192:  stepped(16384, 61440, 4096),
	16384: stepped(32768, 122880, 8192),
}

func stepped(min, max, step int) []int {
	var values []int
	for value := min; value <= max; value += step {
		values = append(values, value)
	}
	return values
}

// FargateSizes returns every valid {cpuUnits, memoryMiB} pair as a fresh slice.
func FargateSizes() [][2]int {
	var sizes [][2]int
	for cpuUnits, memories := range fargateSizes {
		for _, memoryMiB := range memories {
			sizes = append(sizes, [2]int{cpuUnits, memoryMiB})
		}
	}
	return sizes
}

// FargateValid reports whether cpuUnits with memoryMiB is a valid Fargate task size.
func FargateValid(cpuUnits, memoryMiB int) bool {
	for _, allowed := range fargateSizes[cpuUnits] {
		if allowed == memoryMiB {
			return true
		}
	}
	return false
}

// secretScope identifies where a secret lives: account plus resource-name prefix.
type secretScope struct{ account, prefix string }

// parseSecretScope extracts account and prefix (resource name up to and including its last '/')
// from an SSM parameter or Secrets Manager ARN.
func parseSecretScope(arn string) (secretScope, bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[4] == "" {
		return secretScope{}, false
	}
	resource := parts[5]
	slash := strings.LastIndex(resource, "/")
	if slash < 0 {
		return secretScope{}, false
	}
	return secretScope{account: parts[4], prefix: resource[:slash+1]}, true
}

// secretReferences lists every reference ECS resolves through the execution role: container
// secrets, log driver secretOptions and private registry credentials.
func secretReferences(def Definition) []string {
	var references []string
	add := func(value any) {
		if text, _ := value.(string); text != "" {
			references = append(references, text)
		}
	}
	containers, _ := def["containerDefinitions"].([]any)
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		secrets, _ := container["secrets"].([]any)
		for _, secretEntry := range secrets {
			secret, _ := secretEntry.(map[string]any)
			add(secret["valueFrom"])
		}
		logConfig, _ := container["logConfiguration"].(map[string]any)
		options, _ := logConfig["secretOptions"].([]any)
		for _, optionEntry := range options {
			option, _ := optionEntry.(map[string]any)
			add(option["valueFrom"])
		}
		credentials, _ := container["repositoryCredentials"].(map[string]any)
		add(credentials["credentialsParameter"])
	}
	return references
}

// validateSecrets lets a non-admin add only secrets in the draft's own account whose prefix
// already appears in the base definition. Removing or keeping secrets is always allowed.
func validateSecrets(base, draft Definition, accountID string) error {
	existing := map[string]bool{}
	allowedPrefixes := map[string]bool{}
	for _, reference := range secretReferences(base) {
		existing[reference] = true
		if scope, ok := parseSecretScope(reference); ok {
			allowedPrefixes[scope.prefix] = true
		}
	}
	for _, reference := range secretReferences(draft) {
		if existing[reference] {
			continue
		}
		scope, ok := parseSecretScope(reference)
		if !ok || scope.account != accountID || !allowedPrefixes[scope.prefix] {
			return invalid("Changing secrets outside the existing prefixes needs a global admin")
		}
	}
	return nil
}

// executionFetch is one kind of reference the execution role or ECS agent dereferences besides
// secrets: environment files, FSx credentials, a FireLens config file and credential specs.
type executionFetch struct {
	message    string
	references func(def Definition) []string
}

var executionFetches = []executionFetch{
	{"Changing environment files needs a global admin", func(def Definition) []string {
		return collectContainerValues(def, func(container map[string]any, add func(any)) {
			files, _ := container["environmentFiles"].([]any)
			for _, entry := range files {
				file, _ := entry.(map[string]any)
				add(file["value"])
			}
		})
	}},
	{"Changing FSx credentials needs a global admin", func(def Definition) []string {
		var references []string
		volumes, _ := def["volumes"].([]any)
		for _, entry := range volumes {
			volume, _ := entry.(map[string]any)
			fsx, _ := volume["fsxWindowsFileServerVolumeConfiguration"].(map[string]any)
			authorization, _ := fsx["authorizationConfig"].(map[string]any)
			if text, _ := authorization["credentialsParameter"].(string); text != "" {
				references = append(references, text)
			}
		}
		return references
	}},
	{"Changing the FireLens config file needs a global admin", func(def Definition) []string {
		return collectContainerValues(def, func(container map[string]any, add func(any)) {
			firelens, _ := container["firelensConfiguration"].(map[string]any)
			options, _ := firelens["options"].(map[string]any)
			if options["config-file-type"] == "s3" {
				add(options["config-file-value"])
			}
		})
	}},
	{"Changing credential specs needs a global admin", func(def Definition) []string {
		return collectContainerValues(def, func(container map[string]any, add func(any)) {
			specs, _ := container["credentialSpecs"].([]any)
			for _, spec := range specs {
				add(spec)
			}
		})
	}},
}

func collectContainerValues(def Definition, visit func(container map[string]any, add func(any))) []string {
	var values []string
	add := func(value any) {
		if text, _ := value.(string); text != "" {
			values = append(values, text)
		}
	}
	containers, _ := def["containerDefinitions"].([]any)
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		visit(container, add)
	}
	return values
}

// validateExecutionFetches lets a non-admin keep these references as deployed but not add or change
// any: unlike secrets they have no prefix scoping (S3 ARNs carry no account), so any new value is
// a new thing the execution role would fetch. Removing a reference is allowed.
func validateExecutionFetches(base, draft Definition) error {
	for _, fetch := range executionFetches {
		existing := map[string]bool{}
		for _, reference := range fetch.references(base) {
			existing[reference] = true
		}
		for _, reference := range fetch.references(draft) {
			if !existing[reference] {
				return invalid("%s", fetch.message)
			}
		}
	}
	return nil
}

// hostEscalation is one setting that gives a container more reach into the host than a default
// task has. Like executionFetch, each lists the current values as comparable signatures.
type hostEscalation struct {
	message    string
	signatures func(def Definition) []string
}

// containerSignatures collects one signature per value found by visit, prefixed with the container
// name so moving a value to another container counts as adding it.
func containerSignatures(def Definition, visit func(container map[string]any, add func(value any))) []string {
	var signatures []string
	containers, _ := def["containerDefinitions"].([]any)
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		name, _ := container["name"].(string)
		visit(container, func(value any) {
			encoded, _ := json.Marshal(value)
			signatures = append(signatures, name+"|"+string(encoded))
		})
	}
	return signatures
}

// topLevelHost yields a signature when a task-level mode is "host".
func topLevelHost(key string) func(def Definition) []string {
	return func(def Definition) []string {
		if def[key] == "host" {
			return []string{"host"}
		}
		return nil
	}
}

// volumeSignatures yields one signature per volume that carries the given configuration key.
func volumeSignatures(configure func(volume map[string]any) any) func(def Definition) []string {
	return func(def Definition) []string {
		var signatures []string
		volumes, _ := def["volumes"].([]any)
		for _, entry := range volumes {
			volume, _ := entry.(map[string]any)
			if value := configure(volume); value != nil {
				encoded, _ := json.Marshal(value)
				name, _ := volume["name"].(string)
				signatures = append(signatures, name+"|"+string(encoded))
			}
		}
		return signatures
	}
}

// hostEscalations are admin-only for non-admins (spec §7.1, same class as roles and secrets): they
// can own the container host on EC2 capacity. Rules read the canonical decoded form.
var hostEscalations = []hostEscalation{
	{"Changing privileged mode needs a global admin", func(def Definition) []string {
		return containerSignatures(def, func(container map[string]any, add func(any)) {
			if container["privileged"] == true {
				add(true)
			}
		})
	}},
	{"Adding Linux capabilities needs a global admin", func(def Definition) []string {
		return containerSignatures(def, func(container map[string]any, add func(any)) {
			linux, _ := container["linuxParameters"].(map[string]any)
			capabilities, _ := linux["capabilities"].(map[string]any)
			added, _ := capabilities["add"].([]any)
			for _, capability := range added {
				add(capability)
			}
		})
	}},
	{"Changing host devices needs a global admin", func(def Definition) []string {
		return containerSignatures(def, func(container map[string]any, add func(any)) {
			linux, _ := container["linuxParameters"].(map[string]any)
			devices, _ := linux["devices"].([]any)
			for _, device := range devices {
				add(device)
			}
		})
	}},
	{"Sharing the host process namespace needs a global admin", topLevelHost("pidMode")},
	{"Sharing the host IPC namespace needs a global admin", topLevelHost("ipcMode")},
	{"Using host networking needs a global admin", topLevelHost("networkMode")},
	{"Changing host volume mounts needs a global admin", volumeSignatures(func(volume map[string]any) any {
		host, _ := volume["host"].(map[string]any)
		if path, _ := host["sourcePath"].(string); path != "" {
			return path
		}
		return nil
	})},
	{"Changing Docker volume configuration needs a global admin", volumeSignatures(func(volume map[string]any) any {
		return volume["dockerVolumeConfiguration"]
	})},
	{"Changing S3 Files volume configuration needs a global admin", volumeSignatures(func(volume map[string]any) any {
		return volume["s3filesVolumeConfiguration"]
	})},
	{"Changing system controls (sysctls) needs a global admin", func(def Definition) []string {
		return containerSignatures(def, func(container map[string]any, add func(any)) {
			controls, _ := container["systemControls"].([]any)
			for _, control := range controls {
				add(control)
			}
		})
	}},
	{"Changing Docker security options needs a global admin", func(def Definition) []string {
		return containerSignatures(def, func(container map[string]any, add func(any)) {
			options, _ := container["dockerSecurityOptions"].([]any)
			for _, option := range options {
				add(option)
			}
		})
	}},
}

// validateHostEscalations lets a non-admin keep or remove these settings as deployed but not add
// or change any.
func validateHostEscalations(base, draft Definition) error {
	for _, escalation := range hostEscalations {
		existing := map[string]bool{}
		for _, signature := range escalation.signatures(base) {
			existing[signature] = true
		}
		for _, signature := range escalation.signatures(draft) {
			if !existing[signature] {
				return invalid("%s", escalation.message)
			}
		}
	}
	return nil
}

// duplicateContainerName returns a container name used by more than one entry, or "".
func duplicateContainerName(containers []any) string {
	seen := map[string]bool{}
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		name, _ := container["name"].(string)
		if seen[name] {
			return name
		}
		seen[name] = true
	}
	return ""
}

// guardExistingRevision stops a non-admin from rolling the service onto an existing revision that differs
// from the deployed one in something only an admin may change (roles, host access, secrets, what the
// execution role fetches, log destinations): that revision may have been registered by an admin or by
// Terraform, and deploying it would hand over those settings just as a new draft would.
func (s *Service) guardExistingRevision(ctx context.Context, subj authz.Subject, key model.ServiceKey, ecsAPI ECSClient, live ecstypes.Service, family string, revision int) error {
	if subj.Admin {
		return nil
	}
	deployed, err := s.deployedFrom(ctx, key, live)
	if err != nil {
		return err
	}
	out, err := ecsAPI.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{
		TaskDefinition: aws.String(fmt.Sprintf("%s:%d", family, revision))})
	if err != nil {
		return wrapAWS(err)
	}
	if out.TaskDefinition == nil {
		return invalid("Revision :%d was not found", revision)
	}
	target, err := ToRegisterReady(*out.TaskDefinition)
	if err != nil {
		return err
	}
	return validateNonAdminChanges(deployed.Definition, target, key.AccountID)
}
