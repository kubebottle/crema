/*
Copyright 2026 kubebottle.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubebottle/crema/test/utils"
)

var _ = Describe("GPUWorkspace Lifecycle", Ordered, func() {
	const (
		wsNS      = "default"
		baseImg   = "crema-registry:5000/library/alpine:3.20"
		mainWS    = "e2e-workspace"
		sidecarWS = "e2e-sidecar-ws"
		crashWS   = "e2e-crash-ws"
		rebaseWS  = "e2e-rebase-ws"
	)

	AfterAll(func() {
		for _, name := range []string{mainWS, sidecarWS, crashWS, rebaseWS} {
			cmd := exec.Command("kubectl", "delete", "gpuworkspace", name, "-n", wsNS, "--ignore-not-found=true")
			_, _ = utils.Run(cmd)
		}
	})

	It("persists rootfs mutations, whiteouts, and template metadata across 0->1 GPU stop/start", func() {
		By("creating GPUWorkspace with 0 GPUs and template labels/annotations")
		manifest := fmt.Sprintf(`
apiVersion: crema.kubebottle.io/v1alpha1
kind: GPUWorkspace
metadata:
  name: %s
  namespace: %s
spec:
  state: Running
  template:
    metadata:
      labels:
        crema.test/team: platform
      annotations:
        crema.test/note: preserved
    spec:
      terminationGracePeriodSeconds: 2
      containers:
        - name: workspace
          image: %s
          command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
          resources:
            limits:
              nvidia.com/gpu: "0"
`, mainWS, wsNS, baseImg)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for GPUWorkspace to reach Running")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", mainWS, "-n", wsNS, "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		podName := mainWS + "-ws"

		By("verifying template labels, annotations, and RestartPolicyNever propagated to Pod")
		jsonPath := "jsonpath={.metadata.labels.crema\\.test/team}" +
			":{.metadata.annotations.crema\\.test/note}:{.spec.restartPolicy}"
		out, err := utils.Run(exec.Command("kubectl", "get", "pod", podName, "-n", wsNS, "-o", jsonPath))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("platform:preserved:Never"))

		By("mutating rootfs (write file, dotfile, delete /etc/motd for whiteout)")
		_, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "echo CREMA_DATA=ok > /root/data.txt && echo 'export CREMA_OK=1' > /root/.profile && rm -f /etc/motd"))
		Expect(err).NotTo(HaveOccurred())

		By("stopping GPUWorkspace before changing GPU allocation")
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", mainWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Stopped"}}`))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", mainWS, "-n", wsNS,
				"-o", "jsonpath={.status.phase}:{.status.snapshotSeq}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Stopped:1"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())

		By("scaling nvidia.com/gpu to 1 and starting GPUWorkspace")
		patch := `[{"op":"replace","path":"/spec/state","value":"Running"},` +
			`{"op":"replace","path":"/spec/template/spec/containers/0/resources/limits/nvidia.com~1gpu","value":"1"}]`
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", mainWS, "-n", wsNS, "--type=json", "-p", patch))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", mainWS, "-n", wsNS,
				"-o", "jsonpath={.status.phase}:{.status.snapshotSeq}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running:1"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying mutations and whiteout survived stop/resize/start")
		out, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "cat /root/data.txt && cat /root/.profile && test ! -e /etc/motd && echo WHITEOUT_OK"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("CREMA_DATA=ok"))
		Expect(out).To(ContainSubstring("WHITEOUT_OK"))
	})

	It("stops and resumes multi-container workspaces when a sidecar sorts before the main container", func() {
		manifest := fmt.Sprintf(`
apiVersion: crema.kubebottle.io/v1alpha1
kind: GPUWorkspace
metadata:
  name: %s
  namespace: %s
spec:
  state: Running
  template:
    spec:
      terminationGracePeriodSeconds: 2
      containers:
        - name: workspace
          image: %s
          command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
        - name: aa-sidecar
          image: %s
          command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
`, sidecarWS, wsNS, baseImg, baseImg)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", sidecarWS, "-n", wsNS, "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		podName := sidecarWS + "-ws"
		_, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "-c", "workspace", "--",
			"sh", "-c", "echo MAIN_ONLY > /root/main.txt"))
		Expect(err).NotTo(HaveOccurred())

		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", sidecarWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Stopped"}}`))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", sidecarWS, "-n", wsNS,
				"-o", "jsonpath={.status.phase}:{.status.snapshotSeq}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Stopped:1"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", sidecarWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Running"}}`))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", sidecarWS, "-n", wsNS, "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())

		out, err := utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "-c", "workspace", "--",
			"cat", "/root/main.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("MAIN_ONLY"))
	})

	It("automatically salvages uncommitted rootfs changes after container crash", func() {
		manifest := fmt.Sprintf(`
apiVersion: crema.kubebottle.io/v1alpha1
kind: GPUWorkspace
metadata:
  name: %s
  namespace: %s
spec:
  state: Running
  template:
    spec:
      terminationGracePeriodSeconds: 2
      containers:
        - name: workspace
          image: %s
          command: ["sh", "-c", "trap 'exit 1' TERM; while true; do sleep 1; done"]
`, crashWS, wsNS, baseImg)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", crashWS, "-n", wsNS, "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		podName := crashWS + "-ws"
		_, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "echo SALVAGED > /root/important.txt && kill 1"))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "gws", crashWS, "-n", wsNS,
				"-o", "jsonpath={.status.phase}:{.status.snapshotSeq}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("Running:1"))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())

		out, err := utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"cat", "/root/important.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("SALVAGED"))
	})

	It("squashes layers back to base + 1 on periodic rebaseInterval", func() {
		manifest := fmt.Sprintf(`
apiVersion: crema.kubebottle.io/v1alpha1
kind: GPUWorkspace
metadata:
  name: %s
  namespace: %s
spec:
  state: Running
  rebaseInterval: 2
  template:
    spec:
      terminationGracePeriodSeconds: 2
      containers:
        - name: workspace
          image: %s
          command: ["sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"]
`, rebaseWS, wsNS, baseImg)
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		podName := rebaseWS + "-ws"
		waitPhase := func(expected string) {
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "get", "gws", rebaseWS, "-n", wsNS,
					"-o", "jsonpath={.status.phase}:{.status.snapshotSeq}"))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(out)).To(Equal(expected))
			}, 5*time.Minute, 2*time.Second).Should(Succeed())
		}

		// Rev 1
		waitPhase("Running:")
		_, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "echo STEP1 > /root/step1.txt"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", rebaseWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Stopped"}}`))
		Expect(err).NotTo(HaveOccurred())
		waitPhase("Stopped:1")

		// Rev 2 (triggers rebase back to base + 1)
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", rebaseWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Running"}}`))
		Expect(err).NotTo(HaveOccurred())
		waitPhase("Running:1")
		_, err = utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "echo STEP2 > /root/step2.txt"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", rebaseWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Stopped"}}`))
		Expect(err).NotTo(HaveOccurred())
		waitPhase("Stopped:2")

		// Verify WorkspaceSnapshot rev-2 reports rebased=true.
		rebased, err := utils.Run(exec.Command("kubectl", "get", "wsnap", rebaseWS+"-rev-2", "-n", wsNS,
			"-o", "jsonpath={.status.rebased}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(rebased)).To(Equal("true"))

		// Start and verify BOTH step1.txt and step2.txt persisted.
		_, err = utils.Run(exec.Command("kubectl", "patch", "gws", rebaseWS, "-n", wsNS, "--type=merge",
			"-p", `{"spec":{"state":"Running"}}`))
		Expect(err).NotTo(HaveOccurred())
		waitPhase("Running:2")
		out, err := utils.Run(exec.Command("kubectl", "exec", podName, "-n", wsNS, "--",
			"sh", "-c", "cat /root/step1.txt && cat /root/step2.txt"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("STEP1"))
		Expect(out).To(ContainSubstring("STEP2"))
	})
})
