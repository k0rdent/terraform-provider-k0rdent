package realapi

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type tfOperation string

const (
	tfApply    tfOperation = "apply"
	tfPlan     tfOperation = "plan"
	tfDestroy  tfOperation = "destroy"
	tfImport   tfOperation = "import"
	tfInit     tfOperation = "init"
	tfValidate tfOperation = "validate"
	tfOutput   tfOperation = "output"
	tfShow     tfOperation = "show"
	tfStateLS  tfOperation = "state list"
	tfStateRM  tfOperation = "state rm"
)

type tfVariables struct {
	clusterName, workers, clusterType string
	enablePeering                     bool
}

type tfAction struct {
	operation         tfOperation
	vars              tfVariables
	detailed, refresh bool
	addresses         []string
	id, file, name    string
	format            tfOutputFormat
}

type tfOutputFormat string

const (
	tfText tfOutputFormat = ""
	tfJSON tfOutputFormat = "-json"
	tfRaw  tfOutputFormat = "-raw"
)

var (
	tfName    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	tfValue   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./:@+-]*$`)
	tfAddress = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*(\[(0|[1-9][0-9]*|"(?:[^"\\\x00-\x1f]|\\["\\nt])*")\][A-Za-z0-9_.-]*)*$`)
)

func (v tfVariables) args() ([]string, error) {
	var args []string
	if v.clusterName != "" {
		if !tfName.MatchString(v.clusterName) {
			return nil, fmt.Errorf("invalid Terraform cluster name %q", v.clusterName)
		}
		args = append(args, "-var", "cluster_name="+v.clusterName)
	}
	if v.workers != "" {
		if count, err := strconv.Atoi(v.workers); err != nil || count < 0 {
			return nil, fmt.Errorf("invalid Terraform worker count %q", v.workers)
		}
		args = append(args, "-var", "worker_nodes="+v.workers)
	}
	if v.clusterType != "" {
		if strings.HasPrefix(v.clusterType, "/") {
			if !tfValue.MatchString(strings.TrimPrefix(v.clusterType, "/")) {
				return nil, fmt.Errorf("invalid Terraform cluster type %q", v.clusterType)
			}
		} else if !tfValue.MatchString(v.clusterType) {
			return nil, fmt.Errorf("invalid Terraform cluster type %q", v.clusterType)
		}
		args = append(args, "-var=cluster_type="+v.clusterType)
	}
	if v.enablePeering {
		args = append(args, "-var=enable_peering=true")
	}
	return args, nil
}

func (a tfAction) args(noColor bool) ([]string, error) {
	base := []string{string(a.operation)}
	if noColor {
		base = append(base, flagNoColor)
	}
	switch a.operation {
	case tfApply, tfDestroy, tfPlan, tfImport:
		return a.writeArgs(base)
	case tfInit:
		return []string{"init", "-backend=false", "-lockfile=readonly", flagNoInput, flagNoColor}, nil
	case tfValidate:
		return base, nil
	case tfStateLS:
		return []string{"state", "list"}, nil
	case tfStateRM:
		if err := validateTFAddresses(a.addresses); err != nil {
			return nil, err
		}
		return append(append([]string{"state", "rm"}, base[1:]...), a.addresses...), nil
	case tfShow:
		args := append(base, "-json")
		if a.file == "" {
			return args, nil
		}
		if !validPlanFile(a.file) {
			return nil, fmt.Errorf("invalid Terraform plan file %q", a.file)
		}
		return append(args, a.file), nil
	case tfOutput:
		return a.outputArgs(base)
	default:
		return nil, fmt.Errorf("unsupported Terraform operation %q", a.operation)
	}
}

func (a tfAction) outputArgs(base []string) ([]string, error) {
	if a.format != tfText && a.format != tfJSON && a.format != tfRaw {
		return nil, fmt.Errorf("invalid Terraform output format %q", a.format)
	}
	if a.format != tfText {
		base = append(base, string(a.format))
	}
	if a.name != "" {
		if !tfName.MatchString(a.name) {
			return nil, fmt.Errorf("invalid Terraform output name %q", a.name)
		}
		base = append(base, a.name)
	}
	return base, nil
}

func (a tfAction) readArgs() ([]string, error) {
	switch a.operation {
	case tfShow, tfOutput, tfStateLS, tfStateRM:
		return a.args(false)
	default:
		return nil, fmt.Errorf("unsupported Terraform read operation %q", a.operation)
	}
}

func (a tfAction) writeArgs(args []string) ([]string, error) {
	args = append(args, flagNoInput)
	switch a.operation {
	case tfApply, tfDestroy:
		args = append(args, flagAutoApprove)
		if a.file != "" {
			if a.operation != tfApply || !validPlanFile(a.file) {
				return nil, fmt.Errorf("invalid Terraform plan file %q", a.file)
			}
			return append(args, a.file), nil
		}
	case tfPlan:
		var err error
		args, err = a.planArgs(args)
		if err != nil {
			return nil, err
		}
	}
	if len(a.addresses) != 0 {
		if err := validateTFAddresses(a.addresses); err != nil {
			return nil, err
		}
	}
	if a.operation == tfDestroy {
		for _, address := range a.addresses {
			args = append(args, "-target="+address)
		}
	}
	vars, err := a.vars.args()
	if err != nil {
		return nil, err
	}
	args = append(args, vars...)
	if a.operation == tfImport {
		if len(a.addresses) != 1 || !tfValue.MatchString(a.id) {
			return nil, fmt.Errorf("terraform import requires one address and a valid resource ID")
		}
		args = append(args, a.addresses[0], a.id)
	}
	return args, nil
}

func (a tfAction) planArgs(args []string) ([]string, error) {
	if a.refresh {
		args = append(args, "-refresh-only")
	}
	if a.detailed {
		args = append(args, flagDetailedExitcode)
	}
	if a.file != "" {
		if !validPlanFile(a.file) {
			return nil, fmt.Errorf("invalid Terraform plan file %q", a.file)
		}
		args = append(args, "-out="+a.file)
	}
	return args, nil
}

func validateTFAddresses(addresses []string) error {
	if len(addresses) == 0 {
		return fmt.Errorf("missing Terraform resource address")
	}
	for _, address := range addresses {
		if !tfAddress.MatchString(address) {
			return fmt.Errorf("invalid Terraform resource address %q", address)
		}
	}
	return nil
}

func validPlanFile(file string) bool {
	return filepath.Base(file) == file && tfName.MatchString(file) && strings.HasSuffix(file, ".tfplan")
}
