package statusqueue_test

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/pilot/pkg/model"
	"istio.io/istio/pilot/pkg/serviceregistry/ambient/statusqueue"
	"istio.io/istio/pkg/activenotifier"
	"istio.io/istio/pkg/config/schema/kind"
	"istio.io/istio/pkg/kube"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/kclient/clienttest"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/test/util/assert"
)

const waypointBound = model.ConditionType("istio.io/WaypointBound")

// keyedStatus is a status entry whose collection key can differ from the object it writes to,
// like ambient ServiceInfo entries keyed by namespace/hostname.
type keyedStatus struct {
	Key        string
	Target     model.TypedObject
	Conditions model.ConditionSet
}

func (s keyedStatus) GetStatusTarget() model.TypedObject { return s.Target }
func (s keyedStatus) ResourceName() string               { return s.Key }
func (s keyedStatus) GetConditions(map[string]model.Condition) model.ConditionSet {
	return s.Conditions
}

func serviceTarget(name string) model.TypedObject {
	return model.TypedObject{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}, Kind: kind.Service}
}

func boundConditions() model.ConditionSet {
	return model.ConditionSet{waypointBound: {Status: false, Reason: "WaypointIsNotReady"}}
}

type fixture struct {
	svc    kclient.Client[*v1.Service]
	inputs kclient.Client[*v1.ConfigMap]
	col    krt.Collection[keyedStatus]
}

// setup builds a derived status collection from ConfigMap inputs. Each input produces one entry
// whose key is the input name, targeting the Service named by the "target" label, unless the input
// is labeled skip=true, in which case it produces no entry (like a Service converted to ExternalName).
func setup(t *testing.T, notifier *activenotifier.ActiveNotifier) *fixture {
	t.Helper()
	q := statusqueue.NewQueue(notifier)
	c := kube.NewFakeClient()
	svc := kclient.New[*v1.Service](c)
	cms := kclient.New[*v1.ConfigMap](c)
	stop := test.NewStop(t)
	opts := krt.NewOptionsBuilder(stop, "", krt.GlobalDebugHandler)
	inputs := krt.WrapClient[*v1.ConfigMap](cms, opts.WithName("inputs")...)
	col := krt.NewCollection(inputs, func(ctx krt.HandlerContext, i *v1.ConfigMap) *keyedStatus {
		if i.Labels["skip"] == "true" {
			return nil
		}
		return &keyedStatus{
			Key:        i.Name,
			Target:     serviceTarget(i.Labels["target"]),
			Conditions: boundConditions(),
		}
	}, opts.WithName("col")...)
	statusqueue.Register(q, "services", col, func(status keyedStatus) (kclient.Patcher, map[string]model.Condition) {
		s := svc.Get(status.Target.Name, status.Target.Namespace)
		conds := map[string]model.Condition{}
		if s != nil {
			for _, cd := range s.Status.Conditions {
				conds[cd.Type] = model.Condition{Reason: cd.Reason, Status: cd.Status == metav1.ConditionTrue}
			}
		}
		return kclient.ToPatcher(svc), conds
	})
	c.RunAndWait(stop)
	go q.Run(stop)
	return &fixture{svc: svc, inputs: cms, col: col}
}

func (f *fixture) conditions(name string) []string {
	s := f.svc.Get(name, "default")
	if s == nil {
		return nil
	}
	var out []string
	for _, cd := range s.Status.Conditions {
		out = append(out, cd.Type)
	}
	return out
}

func (f *fixture) createService(t *testing.T, name string) {
	clienttest.Wrap(t, f.svc).Create(&v1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}})
}

func (f *fixture) setInput(t *testing.T, name, target string, skip bool) {
	labels := map[string]string{"target": target}
	if skip {
		labels["skip"] = "true"
	}
	clienttest.Wrap(t, f.inputs).CreateOrUpdate(&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels}})
}

func (f *fixture) deleteInput(t *testing.T, name string) {
	clienttest.Wrap(t, f.inputs).Delete(name, "default")
}

// A live object that leaves the derived collection keeps no stale condition.
func TestRetractStatusWhenLiveObjectLeavesCollection(t *testing.T) {
	f := setup(t, activenotifier.New(true))
	f.createService(t, "svc")
	f.setInput(t, "svc-key", "svc", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})

	f.setInput(t, "svc-key", "svc", true)
	assert.EventuallyEqual(t, func() int { return len(f.col.List()) }, 0)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{})
	// The Service itself is still there.
	assert.Equal(t, f.svc.Get("svc", "default") != nil, true)
}

// Deleting the object and its entry is harmless, and status is written again if it comes back.
func TestDeletedObjectLeavesCollection(t *testing.T) {
	f := setup(t, activenotifier.New(true))
	f.createService(t, "svc")
	f.setInput(t, "svc-key", "svc", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})

	clienttest.Wrap(t, f.svc).Delete("svc", "default")
	f.deleteInput(t, "svc-key")
	assert.EventuallyEqual(t, func() int { return len(f.col.List()) }, 0)
	f.createService(t, "svc")
	f.setInput(t, "svc-key", "svc", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})
}

// Several entries can write to one object, such as the hosts of a ServiceEntry. Removing one of
// them must not retract status while another entry still reports it.
func TestKeepStatusWhileAnotherEntryTargetsObject(t *testing.T) {
	f := setup(t, activenotifier.New(true))
	f.createService(t, "svc")
	f.setInput(t, "host-a", "svc", false)
	f.setInput(t, "host-b", "svc", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})
	assert.EventuallyEqual(t, func() int { return len(f.col.List()) }, 2)

	f.deleteInput(t, "host-b")
	assert.EventuallyEqual(t, func() int { return len(f.col.List()) }, 1)
	assert.Consistently(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})

	f.deleteInput(t, "host-a")
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{})
}

// When a key moves to a different object, the previously targeted object gets its status retracted.
func TestRetractStatusWhenKeyMovesToAnotherObject(t *testing.T) {
	f := setup(t, activenotifier.New(true))
	f.createService(t, "old")
	f.createService(t, "new")
	f.setInput(t, "shared-key", "old", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("old") }, []string{string(waypointBound)})

	f.setInput(t, "shared-key", "new", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("new") }, []string{string(waypointBound)})
	assert.EventuallyEqual(t, func() []string { return f.conditions("old") }, []string{})
}

// Entries that leave the collection while this instance is not the leader are retracted once it leads again.
func TestRetractStatusAfterRegainingLeadership(t *testing.T) {
	notifier := activenotifier.New(true)
	f := setup(t, notifier)
	f.createService(t, "svc")
	f.setInput(t, "svc-key", "svc", false)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})

	notifier.StoreAndNotify(false)
	f.setInput(t, "svc-key", "svc", true)
	assert.EventuallyEqual(t, func() int { return len(f.col.List()) }, 0)
	assert.Consistently(t, func() []string { return f.conditions("svc") }, []string{string(waypointBound)})

	notifier.StoreAndNotify(true)
	assert.EventuallyEqual(t, func() []string { return f.conditions("svc") }, []string{})
}
