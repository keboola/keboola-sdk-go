// Package authz asks Connection whether the user behind a request may do an
// action, according to the authorization stage of the project.
//
// A service builds one Client and calls Client.Decide with the features of the
// project, the credential it received and its own rule. Which of the two
// decides depends on the stage:
//
//	stage      who decides          call to Connection
//	Legacy     the rule             none
//	Shadow     the rule             in the background, differences are recorded
//	Enforced   Connection           yes, no answer is an error, never the rule
//
// A service which has the check switched off uses Disabled instead, where the
// rule decides at every stage and every such decision past Legacy is recorded.
//
// A refusal is a Decision which is not allowed. No answer is ErrUnavailable
// (HTTP 503) and a credential which Connection does not accept is
// ErrSubjectInvalid (HTTP 401). Only a refusal may become HTTP 403.
package authz

// Stage is the authorization stage of a project.
type Stage int

const (
	// StageLegacy is a project where only the rule of the service applies.
	StageLegacy Stage = iota
	// StageShadow is a project where the answer of Connection is only compared.
	StageShadow
	// StageEnforced is a project where the answer of Connection decides.
	StageEnforced
)

// Project features which name a stage.
const (
	FeatureShadow        = "authz-shadow"
	FeatureCompatible    = "authz-compatible"
	FeatureFineGrained   = "authz-fine-grained"
	FeatureLegacyRetired = "authz-legacy-retired"
)

// StageOf reads the stage from the features of the project, as the detail of a
// Storage token lists them. A feature which enforces wins over Shadow.
//
// A project without any of the known features is Legacy, also one with another
// feature of the same prefix: not every such feature names a stage. So a new
// stage of Connection has to be known to this package before a project gets it.
func StageOf(projectFeatures []string) Stage {
	stage := StageLegacy
	for _, feature := range projectFeatures {
		switch feature {
		case FeatureCompatible, FeatureFineGrained, FeatureLegacyRetired:
			return StageEnforced
		case FeatureShadow:
			stage = StageShadow
		}
	}

	return stage
}

// String implements fmt.Stringer.
func (s Stage) String() string {
	names := []string{"legacy", "shadow", "enforced"}
	if i := int(s); i >= 0 && i < len(names) {
		return names[i]
	}

	return "unknown"
}
