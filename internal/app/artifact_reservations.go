package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
)

// Unknown reservation fields could carry a file input from a newer writer.
func decodeArtifactReservation(data []byte, out any) error {
	if !json.Valid(data) {
		return errors.New("invalid recovery reservation JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}

// DeployReservationInput reads the file inputs retained in a deploy source
// reservation without opening its original source or captured restore files.
func DeployReservationInput(ctx context.Context, path string, data []byte) (DeployInput, error) {
	var r deploySourceReservation
	if err := decodeArtifactReservation(data, &r); err != nil {
		return DeployInput{}, err
	}
	if !revisionPattern.MatchString(r.Input.Revision) || !fullSnapshotID.MatchString(r.Hash) ||
		filepath.Base(path) != filepath.Base(deploySourceReservationPath("", r.Input)) {
		return DeployInput{}, errors.New("invalid deploy source reservation identity")
	}
	if err := r.Manifest.Validate(); err != nil {
		return DeployInput{}, err
	}
	// Older reservations may predate restore pins. Their input still carries
	// the original paths. If pins exist, every path must agree with that input.
	if len(r.RestorePins) > 0 {
		if _, err := planDeployRestores(ctx, r.Input.Restore, &r.Manifest, &r); err != nil {
			return DeployInput{}, err
		}
	}
	return r.Input, nil
}

// RehearsalReservationInput decodes the candidate checkout kept for a release rehearsal.
func RehearsalReservationInput(path string, data []byte) (RehearseInput, error) {
	var r rehearsalReservation
	if err := decodeArtifactReservation(data, &r); err != nil {
		return RehearseInput{}, err
	}
	if !revisionPattern.MatchString(r.Input.Revision) || filepath.Base(path) != filepath.Base(rehearsalReservationPath("", r.Input)) {
		return RehearseInput{}, errors.New("invalid rehearsal reservation identity")
	}
	return r.Input, r.validate()
}

// MoveTestReservationInput binds a destination rehearsal to its app and candidate revision.
func MoveTestReservationInput(app, name string, data []byte) (MoveStageInput, error) {
	var r moveTestReservation
	if err := decodeArtifactReservation(data, &r); err != nil {
		return MoveStageInput{}, err
	}
	if r.Input.Handoff.App != app || r.Manifest.App != app ||
		!revisionPattern.MatchString(r.Input.Revision) || name != r.Input.Revision+".json" {
		return MoveStageInput{}, errors.New("invalid move test reservation identity")
	}
	if err := checkMigrationHandoff(r.Input.Handoff, "", "rehearsal"); err != nil {
		return MoveStageInput{}, err
	}
	return r.Input, r.Manifest.Validate()
}

// RestoringMoveOwner returns the test for journal inputs that can resume a
// destination's restore. Other valid fence states no longer need stage inputs.
func RestoringMoveOwner(app string, data []byte) (func(MoveStageInput) bool, error) {
	var r migrationRecord
	if err := decodeArtifactReservation(data, &r); err != nil {
		return nil, err
	}
	if err := r.validate(app); err != nil {
		return nil, err
	}
	if r.Role != "target" || r.Phase != "restoring" {
		return nil, nil
	}
	return func(in MoveStageInput) bool {
		return r.matchesTarget(in.Handoff, in.Revision)
	}, nil
}
