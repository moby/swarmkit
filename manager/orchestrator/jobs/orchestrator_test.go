package jobs

import (
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"context"
	"fmt"

	"github.com/docker/go-events"

	"github.com/moby/swarmkit/v2/api"
	"github.com/moby/swarmkit/v2/manager/orchestrator"
	"github.com/moby/swarmkit/v2/manager/orchestrator/testutils"
	"github.com/moby/swarmkit/v2/manager/state/store"
)

// testNode returns a node with the given ID, availability, and state.
func testNode(id string, availability api.NodeSpec_Availability, state api.NodeStatus_State) *api.Node {
	return &api.Node{
		ID:   id,
		Spec: api.NodeSpec{Availability: availability},
		Status: api.NodeStatus{
			State: state,
		},
	}
}

// nodeIs returns a check for passEventsUntil that matches the create or
// update event of a node satisfying check.
func nodeIs(check func(*api.Node) bool) func(events.Event) bool {
	return func(event events.Event) bool {
		switch ev := event.(type) {
		case api.EventCreateNode:
			return check(ev.Node)
		case api.EventUpdateNode:
			return check(ev.Node)
		}
		return false
	}
}

var _ = Describe("Replicated job orchestrator", func() {
	var (
		o          *Orchestrator
		s          *store.MemoryStore
		replicated *fakeReconciler
		global     *fakeReconciler
	)

	BeforeEach(func() {
		s = store.NewMemoryStore(nil)
		o = NewOrchestrator(s)
		replicated = &fakeReconciler{
			serviceErrors: map[string]error{},
		}
		global = &fakeReconciler{
			serviceErrors: map[string]error{},
		}
		o.replicatedReconciler = replicated
		o.globalReconciler = global
		o.restartSupervisor = &fakeRestartSupervisor{}
		o.checkTasksFunc = fakeCheckTasksFunc
	})

	Describe("Starting and stopping", func() {
		It("should stop when Stop is called", func() {
			stopped := testutils.EnsureRuns(func() { o.Run(context.Background()) })
			o.Stop()
			// Eventually here will repeatedly run the matcher against the
			// argument. This means that we will keep checking if stopped is
			// closed until the test times out. Using Eventually instead of
			// Expect ensure we can't race on "stopped".
			Eventually(stopped).Should(BeClosed())
		})
	})

	Describe("initialization", func() {
		BeforeEach(func() {
			// Create some services. 3 replicated jobs and 1 of different
			// service mode
			err := s.Update(func(tx store.Tx) error {
				for i := range 3 {
					serviceReplicated := &api.Service{
						ID: fmt.Sprintf("serviceReplicated%v", i),
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: fmt.Sprintf("serviceReplicated%v", i),
							},
							Mode: &api.ServiceSpec_ReplicatedJob{
								ReplicatedJob: &api.ReplicatedJob{},
							},
						},
					}

					serviceGlobal := &api.Service{
						ID: fmt.Sprintf("serviceGlobal%v", i),
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: fmt.Sprintf("serviceGlobal%v", i),
							},
							Mode: &api.ServiceSpec_GlobalJob{
								GlobalJob: &api.GlobalJob{},
							},
						},
					}

					if err := store.CreateService(tx, serviceReplicated); err != nil {
						return err
					}
					if err := store.CreateService(tx, serviceGlobal); err != nil {
						return err
					}
				}

				return nil
			})

			Expect(err).ToNot(HaveOccurred())
		})

		JustBeforeEach(func() {
			testutils.EnsureRuns(func() { o.Run(context.Background()) })

			// Run and then stop the orchestrator. This will cause it to
			// initialize, performing the consequent reconciliation pass, and
			// then immediately return and exit. Because the call to Stop
			// blocks until Run completes, and because the initialization is
			// not interruptible, this will cause only the initialization to
			// occur.
			o.Stop()
		})

		It("should reconcile each replicated job service that already exists", func() {
			Expect(replicated.servicesReconciled).To(ConsistOf(
				"serviceReplicated0", "serviceReplicated1", "serviceReplicated2",
			))
		})

		It("should reconcile each global job service that already exists", func() {
			Expect(global.servicesReconciled).To(ConsistOf(
				"serviceGlobal0", "serviceGlobal1", "serviceGlobal2",
			))
		})

		It("should call checkTasksFunc for both reconcilers", func() {
			Expect(global.servicesRelated).To(ConsistOf("fakeCheckTasksFuncCalled"))
			Expect(replicated.servicesRelated).To(ConsistOf("fakeCheckTasksFuncCalled"))
		})

		When("an error is encountered reconciling some service", func() {
			BeforeEach(func() {
				replicated.serviceErrors["errService"] = fmt.Errorf("someError")
				err := s.Update(func(tx store.Tx) error {
					errService := &api.Service{
						ID: "errService",
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: "errService",
							},
							Mode: &api.ServiceSpec_ReplicatedJob{
								ReplicatedJob: &api.ReplicatedJob{},
							},
						},
					}
					return store.CreateService(tx, errService)
				})
				Expect(err).ToNot(HaveOccurred())
			})

			It("should continue reconciling other services", func() {
				Expect(replicated.servicesReconciled).To(ConsistOf(
					"serviceReplicated0", "serviceReplicated1", "serviceReplicated2", "errService",
				))
			})
		})
	})

	Describe("receiving events", func() {
		var stopped <-chan struct{}
		BeforeEach(func() {
			stopped = testutils.EnsureRuns(func() { o.Run(context.Background()) })
		})

		AfterEach(func() {
			// If a test needs to stop early, that's no problem, because
			// repeated calls to Stop have no effect.
			o.Stop()
			Eventually(stopped).Should(BeClosed())
		})

		It("should reconcile each replicated job service received", func() {
			// Create some services. Wait a moment, and then check that they
			// are reconciled.
			err := s.Update(func(tx store.Tx) error {
				for i := range 3 {
					service := &api.Service{
						ID: fmt.Sprintf("service%v", i),
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: fmt.Sprintf("service%v", i),
							},
							Mode: &api.ServiceSpec_ReplicatedJob{
								ReplicatedJob: &api.ReplicatedJob{},
							},
						},
					}

					if err := store.CreateService(tx, service); err != nil {
						return err
					}
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			Eventually(replicated.getServicesReconciled).Should(ConsistOf(
				"service0", "service1", "service2",
			))
		})

		It("should reconcile each global job service received", func() {
			err := s.Update(func(tx store.Tx) error {
				for i := range 3 {
					service := &api.Service{
						ID: fmt.Sprintf("service%v", i),
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: fmt.Sprintf("service%v", i),
							},
							Mode: &api.ServiceSpec_GlobalJob{
								GlobalJob: &api.GlobalJob{},
							},
						},
					}

					if err := store.CreateService(tx, service); err != nil {
						return err
					}
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			Eventually(global.getServicesReconciled).Should(ConsistOf(
				"service0", "service1", "service2",
			))
		})

		When("a service is deleted", func() {
			BeforeEach(func() {
				err := s.Update(func(tx store.Tx) error {
					service := &api.Service{
						ID: "serviceDelete",
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: "serviceDelete",
							},
							Mode: &api.ServiceSpec_ReplicatedJob{
								ReplicatedJob: &api.ReplicatedJob{
									MaxConcurrent:    1,
									TotalCompletions: 1,
								},
							},
						},
					}

					if err := store.CreateService(tx, service); err != nil {
						return err
					}

					// create some tasks, like the service was actually running
					task1 := &api.Task{
						ID:           "task1",
						ServiceID:    "serviceDelete",
						DesiredState: api.TaskStateCompleted,
						Status: api.TaskStatus{
							State: api.TaskStateCompleted,
						},
					}

					task2 := &api.Task{
						ID:           "task2",
						ServiceID:    "serviceDelete",
						DesiredState: api.TaskStateCompleted,
						Status: api.TaskStatus{
							State: api.TaskStateRunning,
						},
					}

					if err := store.CreateTask(tx, task1); err != nil {
						return err
					}
					return store.CreateTask(tx, task2)
				})

				Expect(err).NotTo(HaveOccurred())

				// wait for a pass through the reconciler
				Eventually(replicated.getServicesReconciled).Should(ConsistOf(
					"serviceDelete",
				))
			})

			It("should remove tasks when a service is deleted", func() {
				err := s.Update(func(tx store.Tx) error {
					return store.DeleteService(tx, "serviceDelete")
				})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func() []*api.Task {
					var tasks []*api.Task
					s.View(func(tx store.ReadTx) {
						tasks, _ = store.FindTasks(tx, store.ByServiceID("serviceDelete"))
					})
					return tasks
				}).Should(SatisfyAll(
					HaveLen(2),
					WithTransform(
						func(tasks []*api.Task) []api.TaskState {
							states := []api.TaskState{}
							for _, task := range tasks {
								states = append(states, task.DesiredState)
							}
							return states
						},
						ConsistOf(api.TaskStateCompleted, api.TaskStateCompleted),
					),
				))
			})
		})

		When("receiving task events", func() {
			BeforeEach(func() {
				service := &api.Service{
					ID: "service0",
					Spec: api.ServiceSpec{
						Mode: &api.ServiceSpec_ReplicatedJob{
							ReplicatedJob: &api.ReplicatedJob{},
						},
					},
				}

				err := s.Update(func(tx store.Tx) error {
					if err := store.CreateService(tx, service); err != nil {
						return err
					}

					task := &api.Task{
						ID:           "someTask",
						ServiceID:    "service0",
						DesiredState: api.TaskStateCompleted,
						Status: api.TaskStatus{
							State: api.TaskStatePreparing,
						},
					}
					return store.CreateTask(tx, task)
				})
				Expect(err).ToNot(HaveOccurred())
				Eventually(replicated.getServicesReconciled).Should(ConsistOf(
					"service0",
				))
			})

			It("should reconcile the service of a task that has entered a terminal state", func() {
				err := s.Update(func(tx store.Tx) error {
					task := store.GetTask(tx, "someTask")
					task.Status.State = api.TaskStateFailed
					return store.UpdateTask(tx, task)
				})
				Expect(err).ToNot(HaveOccurred())

				// we will have service0 twice -- once from the setup, and
				// once from the reconciliation pass in the test.
				Eventually(replicated.getServicesReconciled).Should(ConsistOf(
					"service0", "service0",
				))
			})

			It("should ignore tasks that are not in a terminal state", func() {
				err := s.Update(func(tx store.Tx) error {
					task := store.GetTask(tx, "someTask")
					task.Status.State = api.TaskStateRunning
					return store.UpdateTask(tx, task)
				})
				Expect(err).ToNot(HaveOccurred())

				Consistently(replicated.getServicesReconciled).Should(ConsistOf(
					"service0",
				))
			})
		})

		When("a node is created or updated", func() {
			// node changes only affect global jobs, so create one global and
			// one replicated job, and make sure only the global job is
			// reconciled.
			BeforeEach(func() {
				err := s.Update(func(tx store.Tx) error {
					globalJob := &api.Service{
						ID: "globalJob",
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: "globalJob",
							},
							Mode: &api.ServiceSpec_GlobalJob{
								GlobalJob: &api.GlobalJob{},
							},
						},
					}

					replicatedJob := &api.Service{
						ID: "replicatedJob",
						Spec: api.ServiceSpec{
							Annotations: api.Annotations{
								Name: "replicatedJob",
							},
							Mode: &api.ServiceSpec_ReplicatedJob{
								ReplicatedJob: &api.ReplicatedJob{},
							},
						},
					}

					if err := store.CreateService(tx, globalJob); err != nil {
						return err
					}
					return store.CreateService(tx, replicatedJob)
				})
				Expect(err).ToNot(HaveOccurred())

				Eventually(global.getServicesReconciled).Should(ConsistOf("globalJob"))
				Eventually(replicated.getServicesReconciled).Should(ConsistOf("replicatedJob"))
			})

			It("should reconcile global jobs when a ready, active node is created", func() {
				err := s.Update(func(tx store.Tx) error {
					return store.CreateNode(tx, testNode("node0", api.NodeAvailabilityActive, api.NodeStatus_READY))
				})
				Expect(err).ToNot(HaveOccurred())

				Eventually(global.getServicesReconciled).Should(ConsistOf("globalJob", "globalJob"))
				Expect(replicated.getServicesReconciled()).To(ConsistOf("replicatedJob"))
			})

			It("should reconcile global jobs when a node becomes ready and active", func() {
				err := s.Update(func(tx store.Tx) error {
					return store.CreateNode(tx, testNode("node0", api.NodeAvailabilityPause, api.NodeStatus_READY))
				})
				Expect(err).ToNot(HaveOccurred())
				Consistently(global.getServicesReconciled).Should(ConsistOf("globalJob"))

				err = s.Update(func(tx store.Tx) error {
					node := store.GetNode(tx, "node0")
					node.Spec.Availability = api.NodeAvailabilityActive
					return store.UpdateNode(tx, node)
				})
				Expect(err).ToNot(HaveOccurred())

				Eventually(global.getServicesReconciled).Should(ConsistOf("globalJob", "globalJob"))
				Expect(replicated.getServicesReconciled()).To(ConsistOf("replicatedJob"))
			})

			It("should not reconcile global jobs when the node is not ready or not active", func() {
				err := s.Update(func(tx store.Tx) error {
					if err := store.CreateNode(tx, testNode("down", api.NodeAvailabilityActive, api.NodeStatus_DOWN)); err != nil {
						return err
					}
					return store.CreateNode(tx, testNode("drained", api.NodeAvailabilityDrain, api.NodeStatus_READY))
				})
				Expect(err).ToNot(HaveOccurred())

				Consistently(global.getServicesReconciled).Should(ConsistOf("globalJob"))
				Expect(replicated.getServicesReconciled()).To(ConsistOf("replicatedJob"))
			})
		})

		It("should not reconcile anything after calling Stop", func() {
			err := s.Update(func(tx store.Tx) error {
				service := &api.Service{
					ID: "service0",
					Spec: api.ServiceSpec{
						Annotations: api.Annotations{
							Name: "service0",
						},
						Mode: &api.ServiceSpec_ReplicatedJob{
							ReplicatedJob: &api.ReplicatedJob{},
						},
					},
				}

				return store.CreateService(tx, service)
			})

			Expect(err).ToNot(HaveOccurred())

			Eventually(replicated.getServicesReconciled).Should(ConsistOf("service0"))

			o.Stop()

			err = s.Update(func(tx store.Tx) error {
				service := &api.Service{
					ID: "service1",
					Spec: api.ServiceSpec{
						Annotations: api.Annotations{
							Name: "service1",
						},
						Mode: &api.ServiceSpec_ReplicatedJob{
							ReplicatedJob: &api.ReplicatedJob{},
						},
					},
				}

				return store.CreateService(tx, service)
			})

			// service1 should never be reconciled.
			Consistently(replicated.getServicesReconciled).Should(ConsistOf("service0"))
		})
	})
})

var _ = Describe("Global job reconciliation on node changes", func() {
	var (
		s *store.MemoryStore
		o *Orchestrator

		service       *api.Service
		completedTask *api.Task
	)

	// jobTasks returns the tasks of the job, keyed by node ID.
	jobTasks := func() map[string][]*api.Task {
		tasks := map[string][]*api.Task{}
		s.View(func(tx store.ReadTx) {
			serviceTasks, err := store.FindTasks(tx, store.ByServiceID(service.ID))
			Expect(err).ToNot(HaveOccurred())
			for _, task := range serviceTasks {
				tasks[task.NodeID] = append(tasks[task.NodeID], task)
			}
		})
		return tasks
	}

	BeforeEach(func() {
		s = store.NewMemoryStore(nil)
		Expect(s).ToNot(BeNil())

		service = &api.Service{
			ID: "globalJob",
			Spec: api.ServiceSpec{
				Mode: &api.ServiceSpec_GlobalJob{
					GlobalJob: &api.GlobalJob{},
				},
			},
			JobStatus: &api.JobStatus{
				JobIteration: api.Version{Index: 1},
			},
		}

		// the job has already run to completion on node1
		completedTask = orchestrator.NewTask(nil, service, 0, "node1")
		completedTask.JobIteration = &api.Version{Index: service.JobStatus.JobIteration.Index}
		completedTask.DesiredState = api.TaskStateCompleted
		completedTask.Status.State = api.TaskStateCompleted

		err := s.Update(func(tx store.Tx) error {
			if err := store.CreateService(tx, service); err != nil {
				return err
			}
			if err := store.CreateNode(tx, testNode("node1", api.NodeAvailabilityActive, api.NodeStatus_READY)); err != nil {
				return err
			}
			return store.CreateTask(tx, completedTask)
		})
		Expect(err).ToNot(HaveOccurred())

		o = NewOrchestrator(s)
	})

	JustBeforeEach(func() {
		// instead of running the orchestrator, just initialize it. this lets
		// us pass events to it one at a time using passEventsUntil, instead of
		// relying on the go scheduler. unlike the tests above, the reconcilers
		// here are real, so we can check the tasks in the store.
		o.init(context.Background())
	})

	AfterEach(func() {
		o.watchCancel()
		s.Close()
	})

	It("should create a task on a node that joins after the job's other tasks have completed", func() {
		// joining the cluster creates the node's record before the node
		// itself is ready
		err := s.Update(func(tx store.Tx) error {
			return store.CreateNode(tx, testNode("node2", api.NodeAvailabilityActive, api.NodeStatus_UNKNOWN))
		})
		Expect(err).ToNot(HaveOccurred())

		passEventsUntil(o, nodeIs(func(n *api.Node) bool { return n.ID == "node2" }))
		Expect(jobTasks()["node2"]).To(BeEmpty())

		// the dispatcher marks the node ready when its agent registers
		err = s.Update(func(tx store.Tx) error {
			node := store.GetNode(tx, "node2")
			node.Status.State = api.NodeStatus_READY
			return store.UpdateNode(tx, node)
		})
		Expect(err).ToNot(HaveOccurred())

		passEventsUntil(o, nodeIs(func(n *api.Node) bool {
			return n.ID == "node2" && n.Status.State == api.NodeStatus_READY
		}))

		tasks := jobTasks()

		// the new node gets one task, belonging to the job's current iteration
		Expect(tasks["node2"]).To(HaveLen(1))
		Expect(tasks["node2"][0].JobIteration).ToNot(BeNil())
		Expect(tasks["node2"][0].JobIteration.Index).To(Equal(service.JobStatus.JobIteration.Index))
		Expect(tasks["node2"][0].DesiredState).To(Equal(api.TaskStateCompleted))

		// the task that already completed is not run again
		Expect(tasks["node1"]).To(HaveLen(1))
		Expect(tasks["node1"][0].ID).To(Equal(completedTask.ID))
		Expect(tasks["node1"][0].Status.State).To(Equal(api.TaskStateCompleted))
	})

	It("should create a task on a node when it becomes eligible", func() {
		// node2 joins paused, so it cannot run the job
		err := s.Update(func(tx store.Tx) error {
			return store.CreateNode(tx, testNode("node2", api.NodeAvailabilityPause, api.NodeStatus_READY))
		})
		Expect(err).ToNot(HaveOccurred())

		passEventsUntil(o, nodeIs(func(n *api.Node) bool { return n.ID == "node2" }))
		Expect(jobTasks()["node2"]).To(BeEmpty())

		// activating the node makes it eligible for the job
		err = s.Update(func(tx store.Tx) error {
			node := store.GetNode(tx, "node2")
			node.Spec.Availability = api.NodeAvailabilityActive
			return store.UpdateNode(tx, node)
		})
		Expect(err).ToNot(HaveOccurred())

		passEventsUntil(o, nodeIs(func(n *api.Node) bool {
			return n.ID == "node2" && n.Spec.Availability == api.NodeAvailabilityActive
		}))

		tasks := jobTasks()
		Expect(tasks["node2"]).To(HaveLen(1))
		Expect(tasks["node2"][0].JobIteration).ToNot(BeNil())
		Expect(tasks["node2"][0].JobIteration.Index).To(Equal(service.JobStatus.JobIteration.Index))
		Expect(tasks["node1"]).To(HaveLen(1))
	})
})
