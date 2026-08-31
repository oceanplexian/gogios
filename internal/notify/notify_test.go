package notify

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/oceanplexian/gogios/internal/objects"
)

type testLogger struct{ msgs []string }

func (l *testLogger) Log(format string, args ...interface{}) {}

func newTestEngine() *NotificationEngine {
	gs := &objects.GlobalState{
		EnableNotifications: true,
		IntervalLength:      60,
	}
	store := objects.NewObjectStore()
	return NewNotificationEngine(gs, store, &testLogger{})
}

func TestServiceNotification_ForcedBypassesAll(t *testing.T) {
	ne := newTestEngine()
	host := &objects.Host{Name: "h1", CurrentState: objects.HostUp}
	contact := &objects.Contact{
		Name:                        "admin",
		ServiceNotificationsEnabled: true,
		ServiceNotificationOptions:  objects.OptCritical | objects.OptRecovery,
		ServiceNotificationCommands: []*objects.Command{{Name: "notify", CommandLine: "true"}},
	}
	svc := &objects.Service{
		Host:                 host,
		Description:          "HTTP",
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: false, // disabled - should be bypassed by force
		NotificationOptions:  objects.OptCritical,
		Contacts:             []*objects.Contact{contact},
	}

	// Without forced, should fail (notifications disabled)
	result := ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0)
	if result == 0 {
		t.Error("expected notification to be blocked when disabled")
	}

	// With forced, should pass
	result = ne.checkServiceNotificationViability(svc, objects.NotificationNormal, objects.NotificationOptionForced)
	if result != 0 {
		t.Error("expected forced notification to pass")
	}
}

func TestServiceNotification_GlobalDisabled(t *testing.T) {
	ne := newTestEngine()
	ne.GlobalState.EnableNotifications = false
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1"},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked when global notifications disabled")
	}
}

func TestStartupGraceBlocksAutomaticButNotForcedNotifications(t *testing.T) {
	ne := newTestEngine()
	ne.SetStartupGraceUntil(time.Now().Add(time.Minute))
	host := &objects.Host{
		Name:                 "h1",
		CurrentState:         objects.HostUp,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
	}
	svc := &objects.Service{
		Host:                 host,
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationOptions:  objects.OptCritical,
	}

	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Fatal("automatic notification passed during startup grace")
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, objects.NotificationOptionForced) != 0 {
		t.Fatal("forced notification must bypass startup grace")
	}

	ne.SetStartupGraceUntil(time.Now().Add(-time.Second))
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) != 0 {
		t.Fatal("automatic notification remained blocked after startup grace")
	}
}

func TestNotifyCurrentProblemsAfterStartupGrace(t *testing.T) {
	ne := newTestEngine()
	contact := &objects.Contact{
		Name:                        "admin",
		ServiceNotificationsEnabled: true,
		ServiceNotificationOptions:  objects.OptCritical | objects.OptRecovery,
		ServiceNotificationCommands: []*objects.Command{{Name: "notify", CommandLine: "true"}},
	}
	host := &objects.Host{Name: "h1", CurrentState: objects.HostUp, StateType: objects.StateTypeHard}
	persistent := &objects.Service{
		Host:                 host,
		Description:          "persistent",
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptCritical | objects.OptRecovery,
		NotificationInterval: 60,
		Contacts:             []*objects.Contact{contact},
	}
	recovered := &objects.Service{
		Host:                 host,
		Description:          "recovered",
		CurrentState:         objects.ServiceOK,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptCritical | objects.OptRecovery,
		Contacts:             []*objects.Contact{contact},
	}
	_ = ne.Store.AddHost(host)
	_ = ne.Store.AddService(persistent)
	_ = ne.Store.AddService(recovered)

	ne.SetStartupGraceUntil(time.Now().Add(-time.Second))
	if got := ne.NotifyCurrentProblems(); got != 1 {
		t.Fatalf("triggered notifications = %d, want 1", got)
	}
	if persistent.CurrentNotificationNumber != 1 {
		t.Fatalf("persistent problem notification number = %d, want 1", persistent.CurrentNotificationNumber)
	}
	if recovered.CurrentNotificationNumber != 0 {
		t.Fatalf("recovered service notification number = %d, want 0", recovered.CurrentNotificationNumber)
	}
}

func TestServiceNotification_SoftStateBlocked(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1", CurrentState: objects.HostUp},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeSoft, // soft state
		NotificationOptions:  objects.OptCritical,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked for soft state")
	}
}

func TestServiceNotification_AcknowledgedBlocked(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1", CurrentState: objects.HostUp},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationOptions:  objects.OptCritical,
		ProblemAcknowledged:  true,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked when problem acknowledged")
	}
}

func TestServiceNotification_RecoveryNoNotif(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1", CurrentState: objects.HostUp},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceOK,
		StateType:            objects.StateTypeHard,
		NotificationOptions:  objects.OptRecovery,
		NotifiedOn:           0, // no previous notification
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked for recovery with no prior notification")
	}
}

func TestServiceNotification_HostDown(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1", CurrentState: objects.HostDown},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationOptions:  objects.OptCritical,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked when host is down")
	}
}

func TestServiceNotification_Downtime(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                   &objects.Host{Name: "h1", CurrentState: objects.HostUp},
		NotificationsEnabled:   true,
		CurrentState:           objects.ServiceCritical,
		StateType:              objects.StateTypeHard,
		NotificationOptions:    objects.OptCritical,
		ScheduledDowntimeDepth: 1,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked during downtime")
	}
}

func TestPlannedCordonSuppressesNormalHostAndServiceNotifications(t *testing.T) {
	ne := newTestEngine()
	now := time.Now()
	host := &objects.Host{
		Name:                 "k8s-local-a1b2c3.fieldio.com",
		CurrentState:         objects.HostDown,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptDown | objects.OptRecovery,
	}
	nodeReady := &objects.Service{
		Host:               host,
		Description:        "K8s Node Ready",
		CurrentState:       objects.ServiceWarning,
		PluginOutput:       "MAINTENANCE - intentionally cordoned: CRITICAL - Cordoned",
		LastCheck:          now,
		FreshnessThreshold: 1800,
	}
	_ = ne.Store.AddHost(host)
	_ = ne.Store.AddService(nodeReady)
	svc := &objects.Service{
		Host:                 host,
		Description:          "K8s Kubelet Health",
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptCritical,
	}

	if ne.checkHostNotificationViability(host, objects.NotificationNormal, 0) == 0 {
		t.Fatal("planned cordon must suppress the dynamic host problem")
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationNormal, 0) == 0 {
		t.Fatal("planned cordon must suppress child service problems")
	}

	nodeReady.LastCheck = now.Add(-31 * time.Minute)
	if ne.hostInPlannedMaintenance(host, now) {
		t.Fatal("maintenance marker must expire with freshness")
	}
}

func TestServiceNotification_AckPassesUnlessOK(t *testing.T) {
	ne := newTestEngine()
	svc := &objects.Service{
		Host:                 &objects.Host{Name: "h1", CurrentState: objects.HostUp},
		NotificationsEnabled: true,
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationOptions:  objects.OptCritical,
	}
	if ne.checkServiceNotificationViability(svc, objects.NotificationAcknowledgement, 0) != 0 {
		t.Error("expected ack notification to pass when service is critical")
	}

	svc.CurrentState = objects.ServiceOK
	if ne.checkServiceNotificationViability(svc, objects.NotificationAcknowledgement, 0) == 0 {
		t.Error("expected ack notification to fail when service is OK")
	}
}

func TestServiceNotification_NumberTracking(t *testing.T) {
	ne := newTestEngine()
	host := &objects.Host{Name: "h1", CurrentState: objects.HostUp}
	contact := &objects.Contact{
		Name:                        "admin",
		ServiceNotificationsEnabled: true,
		ServiceNotificationOptions:  objects.OptCritical | objects.OptRecovery,
		ServiceNotificationCommands: []*objects.Command{{Name: "notify", CommandLine: "true"}},
	}
	svc := &objects.Service{
		Host:                 host,
		Description:          "HTTP",
		CurrentState:         objects.ServiceCritical,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptCritical | objects.OptRecovery,
		NotificationInterval: 5,
		Contacts:             []*objects.Contact{contact},
	}

	ne.ServiceNotification(svc, objects.NotificationNormal, "", "", 0)
	if svc.CurrentNotificationNumber != 1 {
		t.Errorf("expected notification number 1, got %d", svc.CurrentNotificationNumber)
	}
	if svc.NotifiedOn&objects.OptCritical == 0 {
		t.Error("expected NotifiedOn to include critical")
	}
}

func TestHostNotification_BasicFlow(t *testing.T) {
	ne := newTestEngine()
	contact := &objects.Contact{
		Name:                     "admin",
		HostNotificationsEnabled: true,
		HostNotificationOptions:  objects.OptDown | objects.OptRecovery,
		HostNotificationCommands: []*objects.Command{{Name: "notify", CommandLine: "true"}},
	}
	hst := &objects.Host{
		Name:                 "h1",
		CurrentState:         objects.HostDown,
		StateType:            objects.StateTypeHard,
		NotificationsEnabled: true,
		NotificationOptions:  objects.OptDown | objects.OptRecovery,
		NotificationInterval: 5,
		Contacts:             []*objects.Contact{contact},
	}

	ne.HostNotification(hst, objects.NotificationNormal, "", "", 0)
	if hst.CurrentNotificationNumber != 1 {
		t.Errorf("expected notification number 1, got %d", hst.CurrentNotificationNumber)
	}
}

func TestEscalation_ValidRange(t *testing.T) {
	svc := &objects.Service{
		CurrentState:              objects.ServiceCritical,
		CurrentNotificationNumber: 3,
	}
	esc := &objects.ServiceEscalation{
		FirstNotification: 2,
		LastNotification:  5,
		EscalationOptions: objects.OptCritical,
	}
	if !IsValidServiceEscalation(svc, esc, 3, 0) {
		t.Error("expected escalation to be valid for notification 3 in range 2-5")
	}
}

func TestEscalation_OutOfRange(t *testing.T) {
	svc := &objects.Service{
		CurrentState:              objects.ServiceCritical,
		CurrentNotificationNumber: 1,
	}
	esc := &objects.ServiceEscalation{
		FirstNotification: 3,
		LastNotification:  5,
	}
	if IsValidServiceEscalation(svc, esc, 1, 0) {
		t.Error("expected escalation to be invalid for notification 1 in range 3-5")
	}
}

func TestEscalation_BroadcastOverride(t *testing.T) {
	svc := &objects.Service{
		CurrentState:              objects.ServiceCritical,
		CurrentNotificationNumber: 1,
	}
	esc := &objects.ServiceEscalation{
		FirstNotification: 3, // would normally exclude notif #1
	}
	if !IsValidServiceEscalation(svc, esc, 1, objects.NotificationOptionBroadcast) {
		t.Error("expected broadcast to override notification range")
	}
}

func TestGetNextServiceNotificationTime(t *testing.T) {
	svc := &objects.Service{
		NotificationInterval: 30, // 30 intervals = 30 * 60s = 1800s
	}
	now := time.Now()
	next := GetNextServiceNotificationTime(svc, now, 60)
	expected := now.Add(30 * 60 * time.Second)
	if !next.Equal(expected) {
		t.Errorf("expected %v, got %v", expected, next)
	}
}

func TestGetNextServiceNotificationTime_EscalationShortest(t *testing.T) {
	svc := &objects.Service{
		NotificationInterval:      30,
		CurrentState:              objects.ServiceCritical,
		CurrentNotificationNumber: 3,
		Escalations: []*objects.ServiceEscalation{
			{
				FirstNotification:    2,
				LastNotification:     5,
				NotificationInterval: 10, // shorter
				EscalationOptions:    objects.OptCritical,
			},
		},
	}
	now := time.Now()
	next := GetNextServiceNotificationTime(svc, now, 60)
	expected := now.Add(10 * 60 * time.Second)
	if !next.Equal(expected) {
		t.Errorf("expected escalation interval 10*60, got %v vs %v", next, expected)
	}
}

func TestContactViability_DisabledContact(t *testing.T) {
	ne := newTestEngine()
	contact := &objects.Contact{
		Name:                        "admin",
		ServiceNotificationsEnabled: false,
	}
	svc := &objects.Service{
		Host:         &objects.Host{Name: "h1"},
		CurrentState: objects.ServiceCritical,
	}
	if ne.checkContactServiceViability(contact, svc, objects.NotificationNormal, 0) == 0 {
		t.Error("expected blocked when contact notifications disabled")
	}
}

func TestContactViability_ForcedBypass(t *testing.T) {
	ne := newTestEngine()
	contact := &objects.Contact{
		Name:                        "admin",
		ServiceNotificationsEnabled: false,
	}
	svc := &objects.Service{
		Host:         &objects.Host{Name: "h1"},
		CurrentState: objects.ServiceCritical,
	}
	if ne.checkContactServiceViability(contact, svc, objects.NotificationNormal, objects.NotificationOptionForced) != 0 {
		t.Error("expected forced to bypass contact filters")
	}
}

func TestCreateNotificationList_Dedup(t *testing.T) {
	ne := newTestEngine()
	contact := &objects.Contact{Name: "admin"}
	svc := &objects.Service{
		Contacts: []*objects.Contact{contact, contact}, // duplicate
	}
	list := ne.createServiceNotificationList(svc, 0)
	if len(list) != 1 {
		t.Errorf("expected 1 contact after dedup, got %d", len(list))
	}
}

func TestCreateNotificationList_Broadcast(t *testing.T) {
	ne := newTestEngine()
	normalContact := &objects.Contact{Name: "normal"}
	escContact := &objects.Contact{Name: "escalated"}
	svc := &objects.Service{
		CurrentState:              objects.ServiceCritical,
		CurrentNotificationNumber: 3,
		Contacts:                  []*objects.Contact{normalContact},
		Escalations: []*objects.ServiceEscalation{
			{
				FirstNotification: 2,
				LastNotification:  5,
				Contacts:          []*objects.Contact{escContact},
				EscalationOptions: objects.OptCritical,
			},
		},
	}
	list := ne.createServiceNotificationList(svc, objects.NotificationOptionBroadcast)
	if len(list) != 2 {
		t.Errorf("expected 2 contacts with broadcast, got %d", len(list))
	}
}

// TestNotification_ExpandsTimetMacro is a regression test for tickets stamped
// "First seen: 1970-01-01T00:00:00Z".
//
// $TIMET$ was missing from the notification macro map, so ExpandMacros left it
// verbatim in the command line. It is asserted end to end, through the real
// /bin/sh the executor uses, because that shell is what made the omission
// dangerous rather than merely visible: "$TIMET$" survives as a bare "$",
// which looks like an argument instead of a missing one.
func TestNotification_ExpandsTimetMacro(t *testing.T) {
	for _, tc := range []struct{ name, macro string }{
		{"timet", "$TIMET$"},
		{"longdatetime", "$LONGDATETIME$"},
		{"date", "$DATE$"},
		{"time", "$TIME$"},
		{"shortdatetime", "$SHORTDATETIME$"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "arg")
			ne := newTestEngine()
			ne.CmdExecutor = NewCommandExecutor(10 * time.Second)
			host := &objects.Host{Name: "h1", CurrentState: objects.HostUp}
			contact := &objects.Contact{
				Name:                        "bridge",
				ServiceNotificationsEnabled: true,
				ServiceNotificationOptions:  objects.OptCritical,
				ServiceNotificationCommands: []*objects.Command{{
					Name:        "notify",
					CommandLine: "printf '%s' \"" + tc.macro + "\" > " + out,
				}},
			}
			svc := &objects.Service{
				Host:                 host,
				Description:          "HTTP",
				CurrentState:         objects.ServiceCritical,
				StateType:            objects.StateTypeHard,
				NotificationsEnabled: true,
				NotificationOptions:  objects.OptCritical,
				Contacts:             []*objects.Contact{contact},
			}

			before := time.Now().Add(-time.Second).Unix()
			ne.ServiceNotification(svc, objects.NotificationNormal, "", "", 0)

			var got string
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
				b, err := os.ReadFile(out)
				if err == nil && len(b) > 0 {
					got = string(b)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if got == "" {
				t.Fatalf("notification command never wrote %s", out)
			}
			if strings.ContainsAny(got, "$") {
				t.Fatalf("%s was not expanded: command received %q", tc.macro, got)
			}
			if tc.macro != "$TIMET$" {
				return
			}
			ts, err := strconv.ParseInt(got, 10, 64)
			if err != nil {
				t.Fatalf("$TIMET$ expanded to non-numeric %q", got)
			}
			if ts < before || ts > time.Now().Add(time.Second).Unix() {
				t.Fatalf("$TIMET$ expanded to %d, want a timestamp near now", ts)
			}
		})
	}
}
