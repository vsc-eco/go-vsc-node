package test_utils

import (
	"slices"

	"vsc-node/modules/aggregate"
	"vsc-node/modules/db/vsc/contracts"

	"go.mongodb.org/mongo-driver/mongo"
)

type MockContractDb struct {
	aggregate.Plugin
	Contracts map[string]contracts.Contract
	// History keeps every registered version, oldest first, for ContractHistory
	// (contracts.info). As in the real collection, a second version submitted in
	// the same block replaces the first.
	History map[string][]contracts.ContractVersion
}

func (m *MockContractDb) RegisterContract(contractId string, args contracts.Contract) {
	m.Contracts[contractId] = args
	if m.History == nil {
		m.History = make(map[string][]contracts.ContractVersion)
	}
	v := contracts.ContractVersion{
		Code: args.Code, Runtime: args.Runtime, CreationHeight: args.CreationHeight,
		ActivationHeight: max(args.ActivationHeight, args.CreationHeight),
	}
	rows := slices.DeleteFunc(m.History[contractId], func(r contracts.ContractVersion) bool {
		return r.CreationHeight == v.CreationHeight
	})
	m.History[contractId] = append(rows, v)
}

// ContractHistory returns the recorded versions submitted at or below height.
func (m *MockContractDb) ContractHistory(contractId string, height uint64, limit int) ([]contracts.ContractVersion, error) {
	out := make([]contracts.ContractVersion, 0)
	for _, v := range m.History[contractId] {
		if v.CreationHeight <= height && len(out) < limit {
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *MockContractDb) ContractById(contractId string, height uint64) (contracts.Contract, error) {
	info, exists := m.Contracts[contractId]
	if !exists {
		return contracts.Contract{}, mongo.ErrNoDocuments
	}
	return info, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockContractDb) FindContracts(contractId *string, code *string, historical *bool, offset int, limit int) ([]contracts.Contract, error) {
	return []contracts.Contract{}, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockContractDb) FindActiveContracts(contractId *string, code *string, head uint64, offset int, limit int) ([]contracts.Contract, error) {
	return []contracts.Contract{}, nil
}

// GraphQL use only, not implemented in mocks
func (m *MockContractDb) FindPendingUpdates(contractId *string, head uint64, offset int, limit int) ([]contracts.Contract, error) {
	return []contracts.Contract{}, nil
}

// CancelPendingUpdate is a no-op in the single-version mock (the timelock /
// pending-version semantics are covered by the real mongo-backed contracts tests).
func (m *MockContractDb) CancelPendingUpdate(contractId string, head uint64, cancelledHeight uint64, cancelledTx string, targetTx *string) (int, error) {
	return 0, nil
}

type MockContractStateDb struct {
	aggregate.Plugin
	Outputs map[string]contracts.ContractOutput
}

func (m *MockContractStateDb) IngestOutput(inputArgs contracts.IngestOutputArgs) error {
	// Convert IngestOutputArgs to ContractOutput
	output := contracts.ContractOutput{
		Id:          inputArgs.Id,
		ContractId:  inputArgs.ContractId,
		StateMerkle: inputArgs.StateMerkle,
		BlockHeight: inputArgs.AnchoredHeight,
		Metadata:    inputArgs.Metadata,
		Inputs:      inputArgs.Inputs,
		Results:     inputArgs.Results,
	}

	m.Outputs[output.Id] = output
	return nil
}

func (m *MockContractStateDb) GetLastOutput(contractId string, height uint64) (contracts.ContractOutput, error) {
	var lastOutput contracts.ContractOutput
	found := false

	for _, output := range m.Outputs {
		if output.ContractId == contractId && uint64(output.BlockHeight) <= height {
			if !found || output.BlockHeight > lastOutput.BlockHeight {
				lastOutput = output
				found = true
			}
		}
	}

	if !found {
		return contracts.ContractOutput{}, nil // Return empty output and nil error to match original implementation
	}

	return lastOutput, nil
}

// GetLastOutputStrict mirrors the production strict variant: a genuine absence
// (no output <= height) returns mongo.ErrNoDocuments (deterministic), never a
// swallowed empty output — so the #11 bond-lock fail-stop path can tell absence
// from a transient error.
func (m *MockContractStateDb) GetLastOutputStrict(contractId string, height uint64) (contracts.ContractOutput, error) {
	var lastOutput contracts.ContractOutput
	found := false
	for _, output := range m.Outputs {
		if output.ContractId == contractId && uint64(output.BlockHeight) <= height {
			if !found || output.BlockHeight > lastOutput.BlockHeight {
				lastOutput = output
				found = true
			}
		}
	}
	if !found {
		return contracts.ContractOutput{}, mongo.ErrNoDocuments
	}
	return lastOutput, nil
}

func (m *MockContractStateDb) GetOutput(outputId string) *contracts.ContractOutput {
	result := m.Outputs[outputId]
	return &result
}

// GraphQL use only, not implemented in mocks
func (m *MockContractStateDb) FindOutputs(id *string, input *string, contract *string, fromBlock *uint64, toBlock *uint64, offset int, limit int) ([]contracts.ContractOutput, error) {
	return []contracts.ContractOutput{}, nil
}
