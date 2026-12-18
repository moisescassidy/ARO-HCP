// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package framework

// Live ARM proof of the ARO-31078 resubmission behavior (never merge; kept on
// the scratch/aro-31078-live-retry-proof branch only).
//
// The azfake-backed unit tests give every submission a fresh deployment name
// (the fake transports cannot serve a same-name re-PUT), so the behaviors
// Copilot's PR review keeps flagging — same-name ARM resubmission,
// terminal-failure recovery, and nested-template replay through the
// production retry loop — are exercised here against real Azure instead.
//
// The triggering failure must be deterministic, so it is a NIC create
// referencing a vnet/subnet that does not exist yet: ARM validation passes and
// the deployment terminally fails at deploy time. A heal actor creates the
// missing vnet the moment it observes the terminal Failed state — modeling an
// Azure episode that ends — and the resubmission ~30s later must then
// succeed. A genuine InternalServerError cannot be forced on demand, so the
// ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES scratch hook (see
// deployment_failure.go) broadens the retry predicate to any terminal failure
// for the duration of this test. The classifier itself stays covered by the
// unit tests against the real captured payloads.
//
// Run it from a dev login (writes a throwaway resource group per subtest):
//
//	cd test && \
//	ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES=1 \
//	go test -run TestLiveSubmitDeploymentWithRetry -v ./util/framework/ -timeout 30m

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/internal/azsdk"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/azclient"
)

const (
	liveProofVNetName                = "proof-vnet"
	liveProofFlatNICName             = "proof-nic"
	liveProofNestedChildDeployment   = "failingmod"
	liveProofNestedNICName           = "proof-nic-nested"
	liveProofNestedDeploymentWrapper = "Microsoft.Resources/deployments/" + liveProofNestedChildDeployment
)

// liveProofFlatTemplate creates a NIC whose subnet reference cannot be
// resolved at deploy time (the vnet does not exist yet). It passes ARM
// validation and drives the deployment to terminal Failed.
var liveProofFlatTemplate = `{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
  "contentVersion": "1.0.0.0",
  "parameters": {
    "nicName": { "type": "string" },
    "subnetId": { "type": "string" }
  },
  "resources": [
    {
      "type": "Microsoft.Network/networkInterfaces",
      "apiVersion": "2024-01-01",
      "name": "[parameters('nicName')]",
      "location": "[resourceGroup().location]",
      "properties": {
        "ipConfigurations": [
          {
            "name": "ipconfig1",
            "properties": {
              "subnet": { "id": "[parameters('subnetId')]" }
            }
          }
        ]
      }
    }
  ]
}`

// liveProofNestedTemplate wraps the same failing NIC in an inline child
// deployment, like demo.bicep's customerInfra module: the parent's own failed
// operations only carry the generic ResourceDeploymentFailure wrapper, and
// the real failure shows in the child deployment's operations — which
// resolveFailedLeafOperations must expand against real ARM.
var liveProofNestedTemplate = `{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
  "contentVersion": "1.0.0.0",
  "parameters": {
    "subnetId": { "type": "string" }
  },
  "resources": [
    {
      "type": "Microsoft.Resources/deployments",
      "apiVersion": "2022-09-01",
      "name": "failingmod",
      "properties": {
        "mode": "Incremental",
        "template": {
          "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
          "contentVersion": "1.0.0.0",
          "resources": [
            {
              "type": "Microsoft.Network/networkInterfaces",
              "apiVersion": "2024-01-01",
              "name": "proof-nic-nested",
              "location": "[resourceGroup().location]",
              "properties": {
                "ipConfigurations": [
                  {
                    "name": "ipconfig1",
                    "properties": {
                      "subnet": { "id": "[parameters('subnetId')]" }
                    }
                  }
                ]
              }
            }
          ]
        }
      }
    }
  ]
}`

// liveProofHealTemplate creates the vnet (with subnet "default") the failing
// NIC references. Deployed by the heal actor once the proof deployment has
// terminally failed, it models an Azure episode ending.
var liveProofHealTemplate = `{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
  "contentVersion": "1.0.0.0",
  "parameters": {
    "vnetName": { "type": "string" }
  },
  "resources": [
    {
      "type": "Microsoft.Network/virtualNetworks",
      "apiVersion": "2024-01-01",
      "name": "[parameters('vnetName')]",
      "location": "[resourceGroup().location]",
      "properties": {
        "addressSpace": { "addressPrefixes": ["10.0.0.0/16"] },
        "subnets": [
          { "name": "default", "properties": { "addressPrefix": "10.0.0.0/24" } }
        ]
      }
    }
  ]
}`

// liveProofHealOutcome reports what the heal actor observed.
type liveProofHealOutcome struct {
	// sawFailed is set once the actor observed provisioningState Failed on
	// the proof deployment. Together with a Succeeded final result it proves
	// a resubmission happened: a terminally failed submission cannot succeed
	// on its own.
	sawFailed bool
	// opsSummary is the failed-operations summary of the observed failure,
	// captured through the production failedResourceGroupDeploymentOperations
	// path — the exact input the retry loop classifies.
	opsSummary string
	err        error
}

func TestLiveSubmitDeploymentWithRetry(t *testing.T) {
	if os.Getenv("ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES") == "" {
		t.Skip("live ARM proof of ARO-31078: set ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES=1 (requires an az login to a writable dev subscription)")
	}
	if _, err := exec.LookPath("az"); err != nil {
		t.Skipf("az CLI not available: %v", err)
	}

	location := os.Getenv("LOCATION")
	if location == "" {
		location = "westus3"
	}

	t.Run("flat deployment recovers via same-name resubmission", func(t *testing.T) {
		subscriptionID, deploymentsClient, operationsClient, resourceGroupsClient := newLiveProofClients(t)
		resourceGroupName := liveProofResourceGroupName("flat")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		if _, err := CreateResourceGroup(ctx, resourceGroupsClient, resourceGroupName, location, StandardResourceGroupExpiration, 10*time.Minute); err != nil {
			t.Fatalf("failed creating resource group %s: %v", resourceGroupName, err)
		}
		defer deleteLiveProofResourceGroup(t, resourceGroupsClient, resourceGroupName)

		deploymentName := "aro31078-proof-flat-live"
		subnetID := liveProofSubnetID(subscriptionID, resourceGroupName)
		heal := healWhenDeploymentFails(ctx, deploymentsClient, operationsClient, subscriptionID, resourceGroupName, deploymentName)

		resp, err := submitLiveProofDeployment(ctx, deploymentsClient, operationsClient, subscriptionID, resourceGroupName, deploymentName, liveProofFlatTemplate, map[string]any{
			"nicName":  liveProofFlatNICName,
			"subnetId": subnetID,
		})
		if err != nil {
			t.Fatalf("submitDeploymentWithRetry() unexpected error: %v", err)
		}
		if got := ptr.Deref(resp.Name, ""); got != deploymentName {
			t.Errorf("returned deployment name = %q, want the same name %q on every submission", got, deploymentName)
		}
		if got := deploymentProvisioningState(&resp.DeploymentExtended); got != string(armresources.ProvisioningStateSucceeded) {
			t.Errorf("returned provisioning state = %q, want Succeeded", got)
		}

		outcome := <-heal
		if outcome.err != nil {
			t.Errorf("heal actor: %v", outcome.err)
		}
		if !outcome.sawFailed {
			t.Error("heal actor never observed the terminal Failed state; without a terminal failure the recovery did not require a resubmission and the proof is inconclusive")
		}
		if !strings.Contains(outcome.opsSummary, "Create Microsoft.Network/networkInterfaces/"+liveProofFlatNICName) {
			t.Errorf("failed-operations summary %q does not name the failing resource %q", outcome.opsSummary, liveProofFlatNICName)
		}
		t.Logf("observed failed operations: %s", outcome.opsSummary)
	})

	t.Run("nested deployment replays its child via same-name resubmission", func(t *testing.T) {
		subscriptionID, deploymentsClient, operationsClient, resourceGroupsClient := newLiveProofClients(t)
		resourceGroupName := liveProofResourceGroupName("nested")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		if _, err := CreateResourceGroup(ctx, resourceGroupsClient, resourceGroupName, location, StandardResourceGroupExpiration, 10*time.Minute); err != nil {
			t.Fatalf("failed creating resource group %s: %v", resourceGroupName, err)
		}
		defer deleteLiveProofResourceGroup(t, resourceGroupsClient, resourceGroupName)

		deploymentName := "aro31078-proof-nested-live"
		subnetID := liveProofSubnetID(subscriptionID, resourceGroupName)
		heal := healWhenDeploymentFails(ctx, deploymentsClient, operationsClient, subscriptionID, resourceGroupName, deploymentName)

		resp, err := submitLiveProofDeployment(ctx, deploymentsClient, operationsClient, subscriptionID, resourceGroupName, deploymentName, liveProofNestedTemplate, map[string]any{
			"subnetId": subnetID,
		})
		if err != nil {
			t.Fatalf("submitDeploymentWithRetry() unexpected error: %v", err)
		}
		if got := ptr.Deref(resp.Name, ""); got != deploymentName {
			t.Errorf("returned deployment name = %q, want the same name %q on every submission", got, deploymentName)
		}
		if got := deploymentProvisioningState(&resp.DeploymentExtended); got != string(armresources.ProvisioningStateSucceeded) {
			t.Errorf("returned provisioning state = %q, want Succeeded", got)
		}

		// The resubmitted parent must have replayed the child deployment under
		// its identical name.
		child, err := deploymentsClient.Get(ctx, resourceGroupName, liveProofNestedChildDeployment, nil)
		if err != nil {
			t.Fatalf("failed getting the child deployment %s: %v", liveProofNestedChildDeployment, err)
		}
		if got := deploymentProvisioningState(&child.DeploymentExtended); got != string(armresources.ProvisioningStateSucceeded) {
			t.Errorf("child deployment provisioning state = %q, want Succeeded (the resubmission must replay the child under its same name)", got)
		}

		outcome := <-heal
		if outcome.err != nil {
			t.Errorf("heal actor: %v", outcome.err)
		}
		if !outcome.sawFailed {
			t.Error("heal actor never observed the terminal Failed state; without a terminal failure the recovery did not require a resubmission and the proof is inconclusive")
		}
		// The parent's raw failed operations carry only the generic wrapper
		// (Microsoft.Resources/deployments/failingmod); the leaf NIC showing
		// up in the summary proves resolveFailedLeafOperations expanded the
		// child against real ARM.
		if !strings.Contains(outcome.opsSummary, "Create Microsoft.Network/networkInterfaces/"+liveProofNestedNICName) {
			t.Errorf("failed-operations summary %q does not name the leaf resource %q; the nested wrapper was not expanded", outcome.opsSummary, liveProofNestedNICName)
		}
		t.Logf("observed failed operations: %s", outcome.opsSummary)
	})

	t.Run("unhealed failure exhausts the resubmission bound", func(t *testing.T) {
		shortTerminalFailureResubmitDelay(t)

		subscriptionID, deploymentsClient, operationsClient, resourceGroupsClient := newLiveProofClients(t)
		resourceGroupName := liveProofResourceGroupName("exhaust")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		if _, err := CreateResourceGroup(ctx, resourceGroupsClient, resourceGroupName, location, StandardResourceGroupExpiration, 10*time.Minute); err != nil {
			t.Fatalf("failed creating resource group %s: %v", resourceGroupName, err)
		}
		defer deleteLiveProofResourceGroup(t, resourceGroupsClient, resourceGroupName)

		deploymentName := "aro31078-proof-exhaust-live"
		subnetID := liveProofSubnetID(subscriptionID, resourceGroupName)

		// No heal actor: every submission fails identically.
		_, err := submitLiveProofDeployment(ctx, deploymentsClient, operationsClient, subscriptionID, resourceGroupName, deploymentName, liveProofFlatTemplate, map[string]any{
			"nicName":  liveProofFlatNICName,
			"subnetId": subnetID,
		})
		if err == nil {
			t.Fatal("submitDeploymentWithRetry() = nil error, want the bounded exhaustion error")
		}
		for _, want := range []string{
			"failed waiting for deployment",
			"Create Microsoft.Network/networkInterfaces/" + liveProofFlatNICName,
			fmt.Sprintf("still failing with only Azure-internal errors after %d resubmissions", maxTerminalFailureResubmissions),
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q\n does not contain %q", err.Error(), want)
			}
		}
	})
}

// newLiveProofClients builds the ARM clients the proof drives, mirroring the
// production client options from getClientFactoryOptions
// (per_invocation_framework.go): E2E component options, the SDK retry
// profile, the request-attempt tracker, and the LRO poller retry policy.
// Authentication is the logged-in az CLI, like a local e2e dev run.
func newLiveProofClients(t *testing.T) (subscriptionID string, deploymentsClient *armresources.DeploymentsClient, operationsClient *armresources.DeploymentOperationsClient, resourceGroupsClient *armresources.ResourceGroupsClient) {
	t.Helper()

	out, err := exec.Command("az", "account", "show", "--query", "id", "--output", "tsv").CombinedOutput()
	if err != nil {
		t.Fatalf("failed resolving the subscription id via `az account show`: %v: %s", err, out)
	}
	subscriptionID = strings.TrimSpace(string(out))
	if subscriptionID == "" {
		t.Fatal("`az account show --query id` returned an empty subscription id")
	}

	credential, err := azidentity.NewAzureCLICredential(nil)
	if err != nil {
		t.Fatalf("failed building the Azure CLI credential: %v", err)
	}

	baseClientOpts := azsdk.NewClientOptions(azsdk.ComponentE2E)
	baseClientOpts.Retry = azureRetryOptions
	baseClientOpts.PerRetryPolicies = []policy.Policy{&requestAttemptTrackerPolicy{}}
	baseClientOpts.PerCallPolicies = []policy.Policy{
		azclient.NewLROPollerRetryPolicy(nil),
		&sanitizeAuthHeaderPolicy{},
	}
	clientOpts := &azcorearm.ClientOptions{ClientOptions: baseClientOpts}

	if deploymentsClient, err = armresources.NewDeploymentsClient(subscriptionID, credential, clientOpts); err != nil {
		t.Fatalf("failed building the deployments client: %v", err)
	}
	if operationsClient, err = armresources.NewDeploymentOperationsClient(subscriptionID, credential, clientOpts); err != nil {
		t.Fatalf("failed building the deployment operations client: %v", err)
	}
	if resourceGroupsClient, err = armresources.NewResourceGroupsClient(subscriptionID, credential, clientOpts); err != nil {
		t.Fatalf("failed building the resource groups client: %v", err)
	}
	return subscriptionID, deploymentsClient, operationsClient, resourceGroupsClient
}

// submitLiveProofDeployment drives the production submitDeploymentWithRetry
// with the same closures CreateBicepTemplateAndWait wires for
// resource-group-scoped deployments (deployment_helper.go): every submission,
// including resubmissions, re-PUTs the same deployment name.
func submitLiveProofDeployment(ctx context.Context,
	deploymentsClient *armresources.DeploymentsClient,
	operationsClient *armresources.DeploymentOperationsClient,
	subscriptionID, resourceGroupName, deploymentName, templateJSON string,
	parameters map[string]any,
) (armresources.DeploymentsClientCreateOrUpdateResponse, error) {
	templateMap := map[string]interface{}{}
	if err := json.Unmarshal([]byte(templateJSON), &templateMap); err != nil {
		return armresources.DeploymentsClientCreateOrUpdateResponse{}, fmt.Errorf("failed unmarshalling the proof template: %w", err)
	}
	bicepParameters := map[string]interface{}{}
	for k, v := range parameters {
		bicepParameters[k] = map[string]interface{}{"value": v}
	}
	// RG-scoped deployment PUTs must not carry a location (ARM rejects it:
	// InvalidDeployment). Production CreateBicepTemplateAndWait sends an empty
	// Location for RG scope, which the SDK omits; mirror that wire format.
	deploymentProperties := armresources.Deployment{
		Properties: &armresources.DeploymentProperties{
			DebugSetting: &armresources.DebugSetting{DetailLevel: ptr.To("requestContent")},
			Template:     templateMap,
			Parameters:   bicepParameters,
			Mode:         ptr.To(armresources.DeploymentModeIncremental),
		},
	}

	return submitDeploymentWithRetry(ctx,
		fmt.Sprintf("%q in resourcegroup=%q", deploymentName, resourceGroupName),
		true, // WithResubmitOnAzureInternalError(true), as the customer-infra call sites do
		func(ctx context.Context) (*runtime.Poller[armresources.DeploymentsClientCreateOrUpdateResponse], error) {
			return deploymentsClient.BeginCreateOrUpdate(ctx, resourceGroupName, deploymentName, deploymentProperties, nil)
		},
		func(ctx context.Context) (string, error) {
			resp, err := deploymentsClient.Get(ctx, resourceGroupName, deploymentName, nil)
			if err != nil {
				return "", err
			}
			return deploymentProvisioningState(&resp.DeploymentExtended), nil
		},
		func(ctx context.Context) ([]*armresources.DeploymentOperation, error) {
			return failedResourceGroupDeploymentOperations(ctx, operationsClient, subscriptionID, resourceGroupName, deploymentName)
		},
	)
}

// healWhenDeploymentFails polls the proof deployment and, the moment it
// reaches terminal Failed, captures the failed-operations summary through the
// production listing path and then creates the vnet the failing NIC
// references — modeling an Azure episode that ends. The resubmission ~30s
// later must then succeed.
func healWhenDeploymentFails(ctx context.Context,
	deploymentsClient *armresources.DeploymentsClient,
	operationsClient *armresources.DeploymentOperationsClient,
	subscriptionID, resourceGroupName, deploymentName string,
) <-chan liveProofHealOutcome {
	outcome := make(chan liveProofHealOutcome, 2)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				outcome <- liveProofHealOutcome{err: fmt.Errorf("heal actor panicked: %v", r)}
			}
		}()
		for {
			select {
			case <-ctx.Done():
				outcome <- liveProofHealOutcome{err: fmt.Errorf("heal actor stopped before the terminal failure: %w", ctx.Err())}
				return
			case <-time.After(2 * time.Second):
			}
			resp, err := deploymentsClient.Get(ctx, resourceGroupName, deploymentName, nil)
			if err != nil {
				continue
			}
			if deploymentProvisioningState(&resp.DeploymentExtended) != string(armresources.ProvisioningStateFailed) {
				continue
			}

			failedOperations, err := failedResourceGroupDeploymentOperations(ctx, operationsClient, subscriptionID, resourceGroupName, deploymentName)
			opsSummary := ""
			if err != nil {
				opsSummary = fmt.Sprintf("<listing failed operations failed: %v>", err)
			} else {
				opsSummary = failedOperationsSummary(failedOperations)
			}

			healProperties, err := liveProofHealDeploymentProperties()
			if err != nil {
				outcome <- liveProofHealOutcome{sawFailed: true, opsSummary: opsSummary, err: fmt.Errorf("building the heal deployment: %w", err)}
				return
			}
			poller, err := deploymentsClient.BeginCreateOrUpdate(ctx, resourceGroupName, deploymentName+"-heal", healProperties, nil)
			if err != nil {
				outcome <- liveProofHealOutcome{sawFailed: true, opsSummary: opsSummary, err: fmt.Errorf("creating the heal deployment: %w", err)}
				return
			}
			if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: StandardPollInterval}); err != nil {
				outcome <- liveProofHealOutcome{sawFailed: true, opsSummary: opsSummary, err: fmt.Errorf("waiting for the heal deployment: %w", err)}
				return
			}
			outcome <- liveProofHealOutcome{sawFailed: true, opsSummary: opsSummary}
			return
		}
	}()
	return outcome
}

func liveProofHealDeploymentProperties() (armresources.Deployment, error) {
	templateMap := map[string]interface{}{}
	if err := json.Unmarshal([]byte(liveProofHealTemplate), &templateMap); err != nil {
		return armresources.Deployment{}, fmt.Errorf("failed unmarshalling the heal template: %w", err)
	}
	return armresources.Deployment{
		Properties: &armresources.DeploymentProperties{
			Template:   templateMap,
			Parameters: map[string]interface{}{"vnetName": map[string]interface{}{"value": liveProofVNetName}},
			Mode:       ptr.To(armresources.DeploymentModeIncremental),
		},
	}, nil
}

func liveProofSubnetID(subscriptionID, resourceGroupName string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/virtualNetworks/%s/subnets/default",
		subscriptionID, resourceGroupName, liveProofVNetName)
}

func liveProofResourceGroupName(kind string) string {
	return fmt.Sprintf("aro-31078-live-%s-%s", kind, strconv.FormatInt(time.Now().UnixNano(), 36))
}

func deleteLiveProofResourceGroup(t *testing.T, resourceGroupsClient *armresources.ResourceGroupsClient, resourceGroupName string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	poller, err := resourceGroupsClient.BeginDelete(ctx, resourceGroupName, nil)
	if err != nil {
		t.Logf("failed deleting resource group %s: %v", resourceGroupName, err)
		return
	}
	if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: StandardPollInterval}); err != nil {
		t.Logf("failed waiting for the deletion of resource group %s: %v", resourceGroupName, err)
	}
}
