package aws

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

const (
	// sdkModulePath is the AWS SDK module every check below recognises.
	sdkModulePath = "github.com/aws/aws-sdk-go-v2"
	// loadDefaultConfigImport is the ambient configuration loader this surface
	// must never use; probe credentials come only from the assumed reader role.
	loadDefaultConfigImport = sdkModulePath + "/config"
	// sdkServicePath marks the generated clients that carry the operations.
	sdkServicePath = sdkModulePath + "/service/"
)

// awsProductionRoots are the module-relative directories whose production
// code may talk to AWS. Every package under them is type-checked.
var awsProductionRoots = []string{"pkg/aws", "pkg/awsauth"}

// allowedOperationPrefixes is the complete read-only operation surface.
var allowedOperationPrefixes = []string{
	"Describe",
	"List",
	"Get",
	"Lookup",
	"Search",
	"AssumeRole",
	"GetCallerIdentity",
	// Inspector's account status: a batch read of whether scanning is on.
	// Only that call: any other batch call is outside the surface.
	"BatchGetAccountStatus",
}

// writeLevelExceptions are the only operations outside the read-only surface,
// each allowed in exactly one file, named by its path from the module root.
// GenerateCredentialReport only asks IAM to build the account's credential
// report; it changes no identity, key or policy, and it is called only when
// the optional setting is on.
var writeLevelExceptions = map[string]string{
	"GenerateCredentialReport": "pkg/aws/collect/identity.go",
}

// allowedWrite reports whether the file, by its slash path from the module
// root, may call the write-level operation. The path must match exactly: a
// file of the same name in any other folder may not.
func allowedWrite(file, operation string) bool {
	only, ok := writeLevelExceptions[operation]
	return ok && filepath.ToSlash(filepath.Clean(file)) == only
}

// nonOperationMethods are exported client methods that only read local
// configuration and are not AWS operations.
var nonOperationMethods = map[string]bool{
	"Options": true,
}

// sdkOperation is one reference to an AWS operation in type-checked code:
// a call, a method value or a method expression on an SDK client, whatever
// shape the client has.
type sdkOperation struct {
	// file is the slash path from the module root.
	file      string
	line      int
	operation string
	via       string
}

func (op sdkOperation) String() string {
	return fmt.Sprintf("%s:%d: %s through %s", op.file, op.line, op.operation, op.via)
}

// scannedPackage is what the scan found in one package.
type scannedPackage struct {
	path       string
	dir        string
	operations []sdkOperation
	// unknown are references to SDK service package functions the scan
	// cannot name an operation for: a waiter, or a function that is not a
	// constructor. Each is a failure.
	unknown []string
	// importsClient is set when a file imports an SDK client package.
	importsClient bool
}

// isClientPackage reports an SDK service client package, not one of its
// types or document subpackages.
func isClientPackage(path string) bool {
	name, ok := strings.CutPrefix(path, sdkServicePath)
	return ok && name != "" && !strings.Contains(name, "/") && name != "internal"
}

// namedOf returns the named type of t, through one pointer.
func namedOf(t types.Type) *types.Named {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	named, _ := types.Unalias(t).(*types.Named)
	return named
}

// inputOperation names the operation a signature carries when one of its
// parameters is an SDK operation input (*svc.XInput gives X).
func inputOperation(signature *types.Signature) (string, bool) {
	params := signature.Params()
	for index := range params.Len() {
		named := namedOf(params.At(index).Type())
		if named == nil || named.Obj().Pkg() == nil || !isClientPackage(named.Obj().Pkg().Path()) {
			continue
		}
		if operation, ok := strings.CutSuffix(named.Obj().Name(), "Input"); ok && operation != "" {
			return operation, true
		}
	}
	return "", false
}

// operationOf decides whether a referenced function is an AWS operation, and
// which. The decision reads types, not names in the source, so a client is
// recognised however it was obtained or stored:
//   - a method of a type in an SDK client package whose name ends in
//     "Client" (the client, its API interfaces) is the operation it names,
//     including when promoted through an embedded field;
//   - a method of any interface whose parameters include an SDK operation
//     input is that input's operation, so a client behind an interface of
//     our own is still checked;
//   - a function of an SDK client package is a constructor (New...), a
//     paginator constructor (the operation it pages), or unknown.
func operationOf(fn *types.Func) (operation, via string, known, isOperation bool) {
	signature, ok := fn.Type().(*types.Signature)
	if !ok {
		return "", "", true, false
	}
	pkg := fn.Pkg()
	receiver := signature.Recv()
	if receiver == nil {
		if pkg == nil || !isClientPackage(pkg.Path()) {
			return "", "", true, false
		}
		name := fn.Name()
		switch {
		case strings.HasPrefix(name, "New") && strings.HasSuffix(name, "Paginator"):
			return strings.TrimSuffix(strings.TrimPrefix(name, "New"), "Paginator"), pkg.Name() + "." + name, true, true
		case strings.HasPrefix(name, "New") && !strings.HasSuffix(name, "Waiter"):
			return "", "", true, false
		}
		return "", pkg.Name() + "." + name, false, false
	}
	receiverType := receiver.Type()
	described := types.TypeString(receiverType, func(p *types.Package) string { return p.Name() })
	if named := namedOf(receiverType); named != nil && named.Obj().Pkg() != nil && isClientPackage(named.Obj().Pkg().Path()) {
		name := named.Obj().Name()
		switch {
		case strings.HasSuffix(name, "Client"):
			if nonOperationMethods[fn.Name()] {
				return "", "", true, false
			}
			return fn.Name(), described, true, true
		case strings.HasSuffix(name, "Paginator"):
			// Its operation is counted at the paginator's constructor.
			return "", "", true, false
		case strings.HasSuffix(name, "Waiter"):
			return "", described + "." + fn.Name(), false, false
		}
		return "", "", true, false
	}
	if types.IsInterface(receiverType) {
		if operation, ok := inputOperation(signature); ok {
			return operation, described, true, true
		}
	}
	return "", "", true, false
}

// scanTypedFiles finds every reference to an AWS operation in type-checked
// files. Every identifier the type checker resolved is looked at, so calls,
// method values (f := api.DeleteUser), method expressions and promoted
// methods all count.
func scanTypedFiles(positions *token.FileSet, files []*ast.File, info *types.Info, relative func(string) string, into *scannedPackage) {
	for _, file := range files {
		for _, imported := range file.Imports {
			if isClientPackage(strings.Trim(imported.Path.Value, `"`)) {
				into.importsClient = true
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			identifier, ok := node.(*ast.Ident)
			if !ok {
				return true
			}
			fn, ok := info.Uses[identifier].(*types.Func)
			if !ok {
				return true
			}
			position := positions.Position(identifier.Pos())
			operation, via, known, isOperation := operationOf(fn)
			if !known {
				into.unknown = append(into.unknown, fmt.Sprintf("%s:%d: %s is not a known read", relative(position.Filename), position.Line, via))
			}
			if isOperation {
				into.operations = append(into.operations, sdkOperation{file: relative(position.Filename), line: position.Line, operation: operation, via: via})
			}
			return true
		})
	}
}

// violations are the operations outside the read-only surface, less the
// write-level exceptions in the one file each may be called from.
func (scanned scannedPackage) violations() []string {
	out := append([]string(nil), scanned.unknown...)
	for _, op := range scanned.operations {
		if hasAllowedPrefix(op.operation) || allowedWrite(op.file, op.operation) {
			continue
		}
		out = append(out, op.String()+" is outside the read-only surface")
	}
	return out
}

func (scanned scannedPackage) counts() map[string]int {
	out := map[string]int{}
	for _, op := range scanned.operations {
		out[op.operation]++
	}
	return out
}

func hasAllowedPrefix(operation string) bool {
	for _, prefix := range allowedOperationPrefixes {
		if strings.HasPrefix(operation, prefix) {
			return true
		}
	}
	return false
}

// listedPackage is one package as go list reports it.
type listedPackage struct {
	ImportPath     string
	Dir            string
	Export         string
	GoFiles        []string
	IgnoredGoFiles []string
}

// typedSurface is the AWS production code, type-checked.
type typedSurface struct {
	root     string
	exports  map[string]string
	packages []scannedPackage
	// unchecked are production files left out by build constraints that
	// import an SDK client package, so the scan never saw them.
	unchecked []string
}

var (
	surfaceOnce   sync.Once
	surfaceLoaded *typedSurface
	surfaceErr    error
)

// goTool finds the go command of the toolchain running the test.
func goTool() string {
	if path, err := exec.LookPath("go"); err == nil {
		return path
	}
	return filepath.Join(runtime.GOROOT(), "bin", "go")
}

// loadTypedSurface type-checks every AWS production package once per test
// binary. Imports are read from the compiler's export data, which go list
// builds or takes from the build cache; the packages scanned are parsed from
// source and checked with the standard library's type checker.
func loadTypedSurface(t *testing.T) *typedSurface {
	t.Helper()
	surfaceOnce.Do(func() { surfaceLoaded, surfaceErr = typeCheckSurface() })
	if surfaceErr != nil {
		t.Fatal(surfaceErr)
	}
	return surfaceLoaded
}

func typeCheckSurface() (*typedSurface, error) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return nil, err
	}
	args := []string{"list", "-export", "-deps", "-json=ImportPath,Dir,Export,GoFiles,IgnoredGoFiles"}
	for _, dir := range awsProductionRoots {
		args = append(args, "./"+dir+"/...")
	}
	command := exec.Command(goTool(), args...)
	command.Dir = root
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v: %s", err, stderr.String())
	}
	surface := &typedSurface{root: root, exports: map[string]string{}}
	var targets []listedPackage
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var listed listedPackage
		if err := decoder.Decode(&listed); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		surface.exports[listed.ImportPath] = listed.Export
		if surface.isTarget(listed.Dir) {
			targets = append(targets, listed)
		}
	}
	sort.Slice(targets, func(left, right int) bool { return targets[left].ImportPath < targets[right].ImportPath })
	positions := token.NewFileSet()
	imports := surface.importer(positions)
	for _, listed := range targets {
		var files []*ast.File
		for _, name := range listed.GoFiles {
			parsed, err := parser.ParseFile(positions, filepath.Join(listed.Dir, name), nil, 0)
			if err != nil {
				return nil, err
			}
			files = append(files, parsed)
		}
		for _, name := range listed.IgnoredGoFiles {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(positions, filepath.Join(listed.Dir, name), nil, parser.ImportsOnly)
			if err != nil {
				return nil, err
			}
			for _, imported := range parsed.Imports {
				if isClientPackage(strings.Trim(imported.Path.Value, `"`)) {
					surface.unchecked = append(surface.unchecked, surface.relative(filepath.Join(listed.Dir, name)))
					break
				}
			}
		}
		scanned := scannedPackage{path: listed.ImportPath, dir: surface.relative(listed.Dir)}
		if err := checkAndScan(positions, imports, listed.ImportPath, files, surface.relative, &scanned); err != nil {
			return nil, err
		}
		surface.packages = append(surface.packages, scanned)
	}
	if len(surface.packages) == 0 {
		return nil, errors.New("no AWS production packages found")
	}
	return surface, nil
}

func (surface *typedSurface) isTarget(dir string) bool {
	relative := surface.relative(dir)
	for _, root := range awsProductionRoots {
		if relative == root || strings.HasPrefix(relative, root+"/") {
			return true
		}
	}
	return false
}

func (surface *typedSurface) relative(path string) string {
	relative, err := filepath.Rel(surface.root, path)
	if err != nil || strings.HasPrefix(relative, "..") {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(relative)
}

func (surface *typedSurface) importer(positions *token.FileSet) types.Importer {
	return importer.ForCompiler(positions, "gc", func(path string) (io.ReadCloser, error) {
		export := surface.exports[path]
		if export == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(export)
	})
}

// checkAndScan type-checks one package and scans it. Any type error fails:
// an expression the checker could not type is one the scan could not judge.
func checkAndScan(positions *token.FileSet, imports types.Importer, path string, files []*ast.File, relative func(string) string, into *scannedPackage) error {
	var typeErrors []string
	config := types.Config{Importer: imports, Error: func(err error) { typeErrors = append(typeErrors, err.Error()) }}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	_, _ = config.Check(path, positions, files, info)
	if len(typeErrors) > 0 {
		return fmt.Errorf("%s does not type-check, so it can't be scanned: %s", path, strings.Join(typeErrors, "; "))
	}
	scanTypedFiles(positions, files, info, relative, into)
	return nil
}

// scanSource type-checks an in-memory package of the given files against
// the same export data, for the scanner's own tests.
func scanSource(t *testing.T, sources map[string]string) scannedPackage {
	t.Helper()
	surface := loadTypedSurface(t)
	positions := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	var files []*ast.File
	for _, name := range names {
		parsed, err := parser.ParseFile(positions, name, sources[name], 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, parsed)
	}
	scanned := scannedPackage{path: "scratch"}
	if err := checkAndScan(positions, surface.importer(positions), "scratch", files, func(name string) string { return name }, &scanned); err != nil {
		t.Fatal(err)
	}
	return scanned
}

func TestAWSProductionSurfaceIsReadOnly(t *testing.T) {
	surface := loadTypedSurface(t)
	for _, file := range surface.unchecked {
		t.Errorf("%s imports an SDK client but is left out by its build constraints, so it is never type-checked", file)
	}
	total := 0
	for _, scanned := range surface.packages {
		for _, violation := range scanned.violations() {
			t.Error(violation)
		}
		if scanned.importsClient && len(scanned.operations) == 0 {
			t.Errorf("%s imports an SDK client and the scan found no operation in it; the scan is blind there", scanned.dir)
		}
		if len(scanned.operations) > 0 {
			t.Logf("%s: %d operation references, %d distinct operations", scanned.dir, len(scanned.operations), len(scanned.counts()))
		}
		total += len(scanned.operations)
	}
	// Every package known to call AWS must be among those seen calling it.
	seen := map[string]bool{}
	for _, scanned := range surface.packages {
		if len(scanned.operations) > 0 {
			seen[scanned.dir] = true
		}
	}
	for _, dir := range []string{"pkg/aws/collect", "pkg/aws/cost", "pkg/aws/probe", "pkg/aws/settings", "pkg/awsauth"} {
		if !seen[dir] {
			t.Errorf("the scan saw no AWS operation in %s", dir)
		}
	}
	if total == 0 {
		t.Fatal("no AWS SDK operations found to check")
	}
}

// writeShapes are the ways a client can reach a write operation. Each must
// be caught.
var writeShapes = map[string]map[string]string{
	"a client from a helper declared in another file": {
		"helper.go": `package scratch
import ("github.com/aws/aws-sdk-go-v2/aws"; "github.com/aws/aws-sdk-go-v2/service/ec2")
func ec2Client() (*ec2.Client, error) { return ec2.NewFromConfig(aws.Config{}), nil }
`,
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/ec2")
func write(ctx context.Context) {
	api, _ := ec2Client()
	_, _ = api.TerminateInstances(ctx, &ec2.TerminateInstancesInput{})
}
`,
	},
	"an interface-typed client": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/iam")
type reporter interface {
	GenerateCredentialReport(context.Context, *iam.GenerateCredentialReportInput, ...func(*iam.Options)) (*iam.GenerateCredentialReportOutput, error)
	Remove(context.Context, *iam.DeleteUserInput, ...func(*iam.Options)) (*iam.DeleteUserOutput, error)
}
func write(ctx context.Context, r reporter) {
	_, _ = r.Remove(ctx, &iam.DeleteUserInput{})
}
`,
	},
	"a method value": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/aws"; "github.com/aws/aws-sdk-go-v2/service/iam")
func write(ctx context.Context) {
	api := iam.NewFromConfig(aws.Config{})
	remove := api.DeleteUser
	_, _ = remove(ctx, &iam.DeleteUserInput{})
}
`,
	},
	"an embedded client": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/iam")
type wrapped struct{ *iam.Client }
func write(ctx context.Context, w wrapped) {
	_, _ = w.DeleteUser(ctx, &iam.DeleteUserInput{})
}
`,
	},
	"a client in a map": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/iam")
func write(ctx context.Context, clients map[string]*iam.Client) {
	_, _ = clients["x"].DeleteUser(ctx, &iam.DeleteUserInput{})
}
`,
	},
	"a client copied from a struct field": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/iam")
type holder struct{ iamAPI *iam.Client }
func write(ctx context.Context, h holder) {
	api := h.iamAPI
	_, _ = api.DeleteUser(ctx, &iam.DeleteUserInput{})
}
`,
	},
	"a renamed import of the service package": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/aws"; svc "github.com/aws/aws-sdk-go-v2/service/iam")
func write(ctx context.Context) {
	_, _ = svc.NewFromConfig(aws.Config{}).DeleteUser(ctx, &svc.DeleteUserInput{})
}
`,
	},
	"a method expression": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/aws"; "github.com/aws/aws-sdk-go-v2/service/iam")
func write(ctx context.Context) {
	_, _ = (*iam.Client).DeleteUser(iam.NewFromConfig(aws.Config{}), ctx, &iam.DeleteUserInput{})
}
`,
	},
	"the SDK's own API interface": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/ec2")
type terminator interface {
	TerminateInstances(context.Context, *ec2.TerminateInstancesInput, ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error)
}
func write(ctx context.Context, api terminator) {
	_, _ = api.TerminateInstances(ctx, &ec2.TerminateInstancesInput{})
}
`,
	},
	"a type parameter constrained to the operation": {
		"write.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/service/iam")
func write[C interface {
	DeleteUser(context.Context, *iam.DeleteUserInput, ...func(*iam.Options)) (*iam.DeleteUserOutput, error)
}](ctx context.Context, api C) {
	_, _ = api.DeleteUser(ctx, &iam.DeleteUserInput{})
}
`,
	},
}

// TestReadOnlySurfaceScannerSeesEveryClientShape proves the scan itself:
// each shape of client reaching a write operation is a violation, and the
// same shapes with reads pass.
func TestReadOnlySurfaceScannerSeesEveryClientShape(t *testing.T) {
	names := make([]string, 0, len(writeShapes))
	for name := range writeShapes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			scanned := scanSource(t, writeShapes[name])
			violations := scanned.violations()
			if len(violations) == 0 {
				t.Fatalf("no violation; operations seen: %v", scanned.operations)
			}
			for _, violation := range violations {
				if !strings.Contains(violation, "DeleteUser") && !strings.Contains(violation, "TerminateInstances") {
					t.Errorf("unexpected violation %s", violation)
				}
			}
		})
	}

	reads := scanSource(t, map[string]string{
		"helper.go": `package scratch
import ("github.com/aws/aws-sdk-go-v2/aws"; "github.com/aws/aws-sdk-go-v2/service/ec2"; "github.com/aws/aws-sdk-go-v2/service/s3")
func ec2Client() *ec2.Client { return ec2.NewFromConfig(aws.Config{}) }
func s3Client() *s3.Client { return s3.NewFromConfig(aws.Config{}) }
`,
		"read.go": `package scratch
import ("context"; "github.com/aws/aws-sdk-go-v2/aws"; "github.com/aws/aws-sdk-go-v2/service/ec2"; "github.com/aws/aws-sdk-go-v2/service/s3")
type lister interface {
	ListBuckets(context.Context, *s3.ListBucketsInput, ...func(*s3.Options)) (*s3.ListBucketsOutput, error)
}
type holder struct{ api *ec2.Client }
func read(ctx context.Context, h holder, l lister) {
	_, _ = h.api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
	_, _ = ec2Client().DescribeVolumes(ctx, &ec2.DescribeVolumesInput{})
	describe := ec2Client().DescribeImages
	_, _ = describe(ctx, &ec2.DescribeImagesInput{})
	_, _ = l.ListBuckets(ctx, &s3.ListBucketsInput{})
	_ = s3Client().Options()
	_ = aws.String("read-only helper")
}
`,
	})
	if violations := reads.violations(); len(violations) != 0 {
		t.Fatalf("read-only source reported %v", violations)
	}
	got := reads.counts()
	want := map[string]int{"DescribeInstances": 1, "DescribeVolumes": 1, "DescribeImages": 1, "ListBuckets": 1}
	if len(got) != len(want) {
		t.Fatalf("read operations = %v, want %v", got, want)
	}
	for operation, count := range want {
		if got[operation] != count {
			t.Fatalf("read operations = %v, want %v", got, want)
		}
	}
}

// collectorMetadataGets are the only Get operations collectors may call:
// each returns metadata, never object contents or secrets. The three
// resource policy reads return a policy document, which the collector
// reduces in memory to principal, access class and resource pattern; the
// document itself is never stored (policy.go).
var collectorMetadataGets = map[string]bool{
	"GetResources":                 true,
	"GetQueueAttributes":           true,
	"GetPublicAccessBlock":         true,
	"GetBucketPolicyStatus":        true,
	"GetBucketEncryption":          true,
	"GetRestApis":                  true,
	"GetResourceShareAssociations": true,
	"GetBucketPolicy":              true,
	"GetKeyPolicy":                 true,
	"GetRepositoryPolicy":          true,
	// Returns a quota's applied value only.
	"GetServiceQuota": true,
	// Returns a bucket's ACL grantees and permissions, never objects.
	"GetBucketAcl": true,
	// Returns whether a bucket hosts a website (index and routing settings).
	"GetBucketWebsite": true,
	// Returns API Gateway HTTP and WebSocket APIs: id, name, protocol.
	"GetApis": true,
	// Returns an API's route keys and their authorization type.
	"GetRoutes": true,
	// Returns the account's IAM credential report: per user, key ages and
	// last use, password last use and MFA state. Never secrets.
	"GetCredentialReport": true,
	// Returns one role; the collector keeps only RoleLastUsed (time and
	// Region) and reduces the trust policy in memory like ListRoles does.
	"GetRole": true,
	// Returns a trail's event selectors: which management and data events
	// it records. Configuration only, never the events themselves.
	"GetEventSelectors": true,
	// Return the CIDR entries of a customer-managed prefix list a security
	// group names; the collector keeps only whether they hold 0.0.0.0/0 or
	// ::/0.
	"GetManagedPrefixListEntries": true,
	// Return a customer managed policy's default version and that version's
	// document, and a role's inline policy document. The collector reduces
	// each in memory to whether it allows every action on every resource;
	// the document is never stored. Read only for roles another account
	// may assume.
	"GetPolicy":        true,
	"GetPolicyVersion": true,
	"GetRolePolicy":    true,
	// GuardDuty and Security Hub findings: what the service already found,
	// reduced to the type, severity, resource, times and finding ID; every
	// other field of a finding is left out before anything is stored.
	"GetFindings": true,
	// Inspector's account status: whether it scans instances, images or
	// functions in a Region.
	"BatchGetAccountStatus": true,
	// Whether a trail is logging: its status, never its events.
	"GetTrailStatus": true,
	// Whether a GuardDuty detector is enabled.
	"GetDetector": true,
	// Who Versus reads as, when it assumes no role: its own calls are
	// then left out of the probing check.
	"GetCallerIdentity": true,
	// The inline policy a person put on a user, read after the event and
	// reduced in memory to whether it allows everything.
	"GetUserPolicy": true,
}

// TestCollectorsCallOnlyMetadataReads narrows the read-only surface for the
// collectors: Describe and List calls, LookupEvents, and a closed list of
// metadata Gets.
func TestCollectorsCallOnlyMetadataReads(t *testing.T) {
	surface := loadTypedSurface(t)
	called := map[string]int{}
	for _, scanned := range surface.packages {
		if scanned.dir != "pkg/aws/collect" {
			continue
		}
		for _, op := range scanned.operations {
			if !allowedWrite(op.file, op.operation) {
				called[op.operation]++
			}
		}
	}
	for operation := range called {
		switch {
		case strings.HasPrefix(operation, "Describe"), strings.HasPrefix(operation, "List"), operation == "LookupEvents":
		case collectorMetadataGets[operation]:
		default:
			t.Errorf("collectors call %s, outside Describe, List, LookupEvents and the metadata Gets", operation)
		}
	}
	for _, expected := range []string{"DescribeInstances", "DescribeTargetHealth", "GetBucketEncryption", "GetQueueAttributes", "LookupEvents", "DescribeAlarms",
		"DescribeNetworkAcls", "DescribeImages", "DescribeSnapshots", "DescribeVolumes", "ListHostedZones", "DescribeTransitGateways", "GetEventSelectors"} {
		if called[expected] == 0 {
			t.Errorf("scan did not see %s; collectors are not being checked", expected)
		}
	}
	if len(called) < 50 {
		t.Fatalf("scan saw %d distinct collector operations; expected the whole catalog", len(called))
	}
}

// TestAWSPackagesKeepTheirLayering: the model is a standard-library leaf,
// the store and change pipeline never talk to AWS, and nothing under
// pkg/aws reaches into the Kubernetes connector.
func TestAWSPackagesKeepTheirLayering(t *testing.T) {
	err := filepath.WalkDir(".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return err
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		directory := filepath.ToSlash(filepath.Dir(name))
		for _, imported := range parsed.Imports {
			path := strings.Trim(imported.Path.Value, `"`)
			if strings.Contains(path, "/pkg/kubernetes") {
				t.Errorf("%s imports %s", name, path)
			}
			switch directory {
			case "model":
				if strings.Contains(path, ".") {
					t.Errorf("%s: the model must import only the standard library, found %s", name, path)
				}
			case "snapshot", "changes":
				if strings.HasPrefix(path, sdkModulePath) {
					t.Errorf("%s: %s must not call AWS, found %s", name, directory, path)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestWriteLevelExceptionIsScopedToOneFile keeps each write-level exception
// to the one file allowed to make it, by its exact path from the module
// root: the same call from any other file, including one of the same name
// in a look-alike folder, is still a violation.
func TestWriteLevelExceptionIsScopedToOneFile(t *testing.T) {
	cases := []struct {
		file string
		want bool
	}{
		{"pkg/aws/collect/identity.go", true},
		{"pkg/aws/collect/volumes.go", false},
		{"pkg/aws/cost/identity.go", false},
		{"pkg/awsauth/identity.go", false},
		{"pkg/aws/recollect/identity.go", false},
		{"pkg/aws/cost/collect/identity.go", false},
		{"pkg/awsauth/collect/identity.go", false},
		{"pkg/aws/collect/sub/identity.go", false},
		{"collect/identity.go", false},
	}
	for _, c := range cases {
		if got := allowedWrite(c.file, "GenerateCredentialReport"); got != c.want {
			t.Errorf("allowedWrite(%s) = %v, want %v", c.file, got, c.want)
		}
		scanned := scannedPackage{operations: []sdkOperation{{file: c.file, line: 9, operation: "GenerateCredentialReport", via: "*iam.Client"}}}
		if got := len(scanned.violations()) == 0; got != c.want {
			t.Errorf("GenerateCredentialReport from %s passes = %v, want %v", c.file, got, c.want)
		}
	}
	scanned := scannedPackage{operations: []sdkOperation{{file: "pkg/aws/collect/identity.go", line: 9, operation: "DeleteUser", via: "*iam.Client"}}}
	if len(scanned.violations()) == 0 {
		t.Error("a write that is not an exception passed in the excepted file")
	}
}
