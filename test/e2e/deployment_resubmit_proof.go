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

package e2e

// Scratch-branch live ARM proof of the ARO-31078 resubmission through the
// full CreateBicepTemplateAndWait path (never merge; kept on
// scratch/aro-31078-live-retry-proof only).
//
// The azfake-backed unit tests give every submission a fresh deployment name
// (the fake transports cannot serve a same-name re-PUT), so this spec drives
// the production e2e deployment path against real Azure with a deterministic
// terminal failure: a nested module whose NIC create references a vnet/subnet
// that does not exist yet. ARM validation passes, the deployment terminally
// fails at deploy time, a heal actor creates the missing vnet (modeling an
// Azure episode that ends), and the resubmission of the same deployment name
// must recover the spec — replaying the nested child under its same name.
//
// A genuine InternalServerError cannot be forced on demand, so the
// ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES scratch hook (deployment_failure.go)
// broadens the retry predicate to any terminal failure for this run.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/test/util/framework"
	"github.com/Azure/ARO-HCP/test/util/labels"
)

// proofResubmitNestedTemplate is a customer-infra-style parent with an inline
// child module "failingmod" whose NIC create references a vnet/subnet that
// does not exist yet: the parent's own failed operations carry only the
// generic ResourceDeploymentFailure wrapper, and the real failure shows in
// the child's operations.
const proofResubmitNestedTemplate = `{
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

var _ = Describe("Bicep deployment resubmission", func() {
	It("recovers a terminally failed deployment by re-PUTting the same name against real ARM",
		labels.RequireNothing,
		labels.Low,
		labels.Positive,
		labels.MIContainers(0),
		func(ctx context.Context) {
			if os.Getenv("ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES") == "" {
				Skip("scratch live-ARM proof: set ARO_E2E_RESUBMIT_ALL_TERMINAL_FAILURES=1 (requires an az login to a writable dev subscription)")
			}

			tc := framework.NewTestContext()

			By("creating a resource group")
			// tc.NewResourceGroup registers the group for the suite's
			// DeferCleanup, which lists HCP clusters through the RP frontend
			// before deleting — there is no frontend in this pure-ARM run, so
			// the proof manages its own resource group instead.
			resourceGroupsClient := tc.GetARMResourcesClientFactoryOrDie(ctx).NewResourceGroupsClient()
			resourceGroupName := framework.SuffixName("aro31078-proof", rand.String(12), 64)
			_, err := framework.CreateResourceGroup(ctx, resourceGroupsClient, resourceGroupName, tc.Location(), framework.StandardResourceGroupExpiration, 10*time.Minute)
			Expect(err).NotTo(HaveOccurred(), "failed to create the proof resource group")
			DeferCleanup(func() {
				deleteCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				poller, err := resourceGroupsClient.BeginDelete(deleteCtx, resourceGroupName, nil)
				if err != nil {
					GinkgoLogr.Error(err, "failed to delete the proof resource group", "resourceGroup", resourceGroupName)
					return
				}
				if _, err := poller.PollUntilDone(deleteCtx, &runtime.PollUntilDoneOptions{Frequency: framework.StandardPollInterval}); err != nil {
					GinkgoLogr.Error(err, "failed to wait for the proof resource group deletion", "resourceGroup", resourceGroupName)
				}
			})

			deploymentName := "aro31078-proof-e2e-live"

			By("resolving the subnet id the failing NIC references")
			subscriptionID, err := tc.SubscriptionID(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to resolve the subscription id")
			subnetID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/virtualNetworks/proof-vnet/subnets/default",
				subscriptionID, resourceGroupName)

			By("starting the heal actor that creates the missing vnet once the deployment terminally fails")
			healErrc := proofResubmitHealWhenDeploymentFails(ctx, resourceGroupName, deploymentName)

			By("deploying the proof template through the production CreateBicepTemplateAndWait path")
			deployment, err := tc.CreateBicepTemplateAndWait(ctx,
				framework.WithTemplateFromBytes([]byte(proofResubmitNestedTemplate)),
				framework.WithDeploymentName(deploymentName),
				framework.WithScope(framework.BicepDeploymentScopeResourceGroup),
				framework.WithClusterResourceGroup(resourceGroupName),
				framework.WithParameters(map[string]any{"subnetId": subnetID}),
				framework.WithTimeout(10*time.Minute),
				// Customer infra opts in (ARO-31078).
				framework.WithResubmitOnAzureInternalError(true),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to recover the terminally failed deployment via same-name resubmission")
			Expect(ptr.Deref(deployment.Name, "")).To(Equal(deploymentName), "the resubmission must reuse the deployment name")
			Expect(string(ptr.Deref(deployment.Properties.ProvisioningState, ""))).To(Equal("Succeeded"),
				"the resubmitted deployment must have succeeded")

			By("verifying the heal actor observed the terminal failure before the recovery")
			select {
			case err := <-healErrc:
				Expect(err).NotTo(HaveOccurred(), "the heal actor failed")
			case <-time.After(30 * time.Second):
				Fail("the deployment never reached terminal Failed state before succeeding; the recovery did not exercise resubmission (proof inconclusive)")
			}
		})
})

// proofResubmitHealWhenDeploymentFails polls the proof deployment via the az
// CLI and, the moment it reaches terminal Failed, creates the vnet the
// failing NIC references — modeling an Azure episode that ends. The
// resubmission ~30s later must then succeed.
func proofResubmitHealWhenDeploymentFails(ctx context.Context, resourceGroupName, deploymentName string) <-chan error {
	errc := make(chan error, 2)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				errc <- fmt.Errorf("heal actor panicked: %v", r)
			}
		}()
		for {
			select {
			case <-ctx.Done():
				errc <- fmt.Errorf("heal actor stopped before the terminal failure: %w", ctx.Err())
				return
			case <-time.After(3 * time.Second):
			}
			out, err := exec.CommandContext(ctx, "az", "deployment", "group", "show",
				"-g", resourceGroupName, "-n", deploymentName,
				"--query", "properties.provisioningState", "-o", "tsv").Output()
			if err != nil {
				continue
			}
			if strings.TrimSpace(string(out)) != "Failed" {
				continue
			}
			GinkgoLogr.Info("observed terminal Failed state; healing by creating the missing vnet",
				"resourceGroup", resourceGroupName, "deployment", deploymentName)
			out, err = exec.CommandContext(ctx, "az", "network", "vnet", "create",
				"-g", resourceGroupName, "-n", "proof-vnet",
				"--address-prefix", "10.0.0.0/16",
				"--subnet-name", "default", "--subnet-prefix", "10.0.0.0/24").CombinedOutput()
			if err != nil {
				errc <- fmt.Errorf("creating the missing vnet failed: %v: %s", err, out)
				return
			}
			errc <- nil
			return
		}
	}()
	return errc
}
