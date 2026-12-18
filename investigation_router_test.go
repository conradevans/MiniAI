package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func testShadowRouterContext() ShadowRouterContext {
	return ShadowRouterContext{
		Now: time.Date(2026, 9, 22, 16, 30, 0, 0, time.UTC),
		Entities: []RouterEntity{
			{
				Subject: EvidenceSubject{Kind: SubjectApplication, ID: "myscheduler", Name: "MyScheduler"},
				Aliases: []string{"my scheduler", "myscheduler"},
			},
			{
				Subject: EvidenceSubject{Kind: SubjectApplication, ID: "golf-mullet", Name: "Golf Mullet"},
				Aliases: []string{"golf mullet", "golf-mullet"},
			},
			{
				Subject: EvidenceSubject{Kind: SubjectApplication, ID: "minideploy", Name: "MiniDeploy"},
				Aliases: []string{"mini deploy", "minideploy"},
			},
		},
	}
}

func TestShadowRouterCurrentHealthParaphrasesShareRoute(t *testing.T) {
	for _, question := range []string{
		"Is the Dell healthy now?",
		"How is the Dell doing?",
		"What is the current health of the Dell?",
		"Is the Dell in a normal condition?",
	} {
		route := buildShadowInvestigationRoute(question, testShadowRouterContext())
		if route.ID != RouteCurrentPlatformHealth {
			t.Fatalf("question=%q route=%q frame=%+v", question, route.ID, route.Frame)
		}
		if route.Frame.Goal != GoalCurrentAssessment || route.Frame.Exactness != ExactnessJudgment {
			t.Fatalf("question=%q goal/exactness=%q/%q", question, route.Frame.Goal, route.Frame.Exactness)
		}
	}
}

func TestCurrentHealthRequirementsStayNarrow(t *testing.T) {
	route := buildShadowInvestigationRoute("Is the Dell healthy?", testShadowRouterContext())
	assertRequirementTypes(t, route, []EvidenceType{EvidenceTypeCurrentPlatformState})
	for _, requirement := range route.Requirements {
		if requirement.Type == EvidenceTypeDatabaseBackups ||
			requirement.Type == EvidenceTypeRepositorySearch ||
			requirement.Type == EvidenceTypeRepositoryContent ||
			requirement.Type == EvidenceTypeRuntimeFailures ||
			requirement.Type == EvidenceTypeDeploymentFailures {
			t.Fatalf("current health included unrelated requirement: %+v", requirement)
		}
		if requirement.Freshness.Defined {
			t.Fatalf("current freshness invented an SLA: %+v", requirement.Freshness)
		}
	}
}

func TestThermalInvestigationRequirements(t *testing.T) {
	route := buildShadowInvestigationRoute("Does the Dell look like it is overheating today?", testShadowRouterContext())
	if route.ID != RouteThermalInvestigation {
		t.Fatalf("route=%q frame=%+v", route.ID, route.Frame)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeCurrentPlatformState,
		EvidenceTypeHostHistory,
		EvidenceTypeThermalHistory,
	})
}

func TestRestartExplanationRequirements(t *testing.T) {
	route := buildShadowInvestigationRoute("Why did the Dell restart yesterday?", testShadowRouterContext())
	if route.ID != RouteRestartInvestigation {
		t.Fatalf("route=%q frame=%+v", route.ID, route.Frame)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeActivityTimeline,
		EvidenceTypeHostHistory,
		EvidenceTypeInfrastructureEvents,
		EvidenceTypeRecoveryTimeline,
		EvidenceTypeThermalHistory,
	})
	for _, requirement := range route.Requirements {
		if requirement.Window == nil || requirement.Window.Kind != TemporalYesterday {
			t.Fatalf("requirement did not preserve yesterday scope: %+v", requirement)
		}
	}
}

func TestApplicationRestartAssessmentUsesApplicationStatusEvidence(t *testing.T) {
	context := testShadowRouterContext()
	context.Entities = append(context.Entities, RouterEntity{
		Subject: EvidenceSubject{
			Kind: SubjectApplication,
			ID:   "miniai-restart-canary",
			Name: "miniai-restart-canary",
		},
		Aliases: []string{"miniai-restart-canary"},
	})
	question := "Investigate the current health of the application miniai-restart-canary. Does the available evidence indicate that it needs a restart?"
	route := buildShadowInvestigationRoute(question, context)
	if route.ID != RouteApplicationCurrent || route.Resolution != RouteResolutionSupported ||
		route.Frame.Goal != GoalCurrentAssessment || route.Frame.Ambiguity.Ambiguous ||
		len(route.Frame.Subjects) != 1 ||
		route.Frame.Subjects[0] != (EvidenceSubject{
			Kind: SubjectApplication,
			ID:   "miniai-restart-canary",
			Name: "miniai-restart-canary",
		}) {

		t.Fatalf("application restart assessment route=%+v", route)
	}
	assertRequirementTypes(t, route, []EvidenceType{EvidenceTypeCurrentApplication})
	if route.Requirements[0].Subject != route.Frame.Subjects[0] {
		t.Fatalf("application identity was not preserved: route=%+v", route)
	}

	ambiguous := buildShadowInvestigationRoute(
		"Investigate the current health of MyScheduler and Golf Mullet. Does either application need a restart?",
		context,
	)
	if ambiguous.ID != RouteUnresolved || ambiguous.Resolution != RouteResolutionAmbiguous ||
		!ambiguous.Frame.Ambiguity.Ambiguous || ambiguous.Frame.Ambiguity.Reason != "multiple_subjects" ||
		len(ambiguous.Frame.Ambiguity.Candidates) != 2 || len(ambiguous.Requirements) != 0 {

		t.Fatalf("application restart ambiguity was not preserved: %+v", ambiguous)
	}
}

func TestApplicationPerformanceAssessmentTakesPrecedenceOverRestartWording(t *testing.T) {
	route := buildShadowInvestigationRoute(
		"Is MyScheduler slow right now, and should it be restarted?",
		testShadowRouterContext(),
	)
	if route.ID != RouteApplicationPerformance || route.Resolution != RouteResolutionSupported ||
		route.Frame.Goal != GoalCurrentAssessment || route.Frame.Ambiguity.Ambiguous ||
		len(route.Frame.Subjects) != 1 || route.Frame.Subjects[0].ID != "myscheduler" {

		t.Fatalf("application performance/restart route=%+v", route)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeApplicationHistory,
		EvidenceTypeCurrentApplication,
		EvidenceTypeHostHistory,
		EvidenceTypeServiceHistory,
	})
}

func TestDellRestartAssessmentRetainsRecoveryEvidence(t *testing.T) {
	question := "Investigate the current health of the Dell. Does the available evidence indicate that it needs a reboot?"
	route := buildShadowInvestigationRoute(question, testShadowRouterContext())
	if route.ID != RouteRestartInvestigation || route.Resolution != RouteResolutionSupported ||
		len(route.Frame.Subjects) != 1 || route.Frame.Subjects[0].Kind != SubjectHost ||
		route.Frame.Subjects[0].ID != "dell" {

		t.Fatalf("Dell restart assessment route=%+v", route)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeActivityTimeline,
		EvidenceTypeHostHistory,
		EvidenceTypeInfrastructureEvents,
		EvidenceTypeRecoveryTimeline,
		EvidenceTypeThermalHistory,
	})
}

func TestDeploymentCorrelationRequirements(t *testing.T) {
	route := buildShadowInvestigationRoute(
		"Did the latest deployment cause Golf Mullet to slow down in the last 24 hours?",
		testShadowRouterContext(),
	)
	if route.ID != RouteDeploymentCorrelation {
		t.Fatalf("route=%q frame=%+v", route.ID, route.Frame)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeActivityTimeline,
		EvidenceTypeApplicationHistory,
		EvidenceTypeCurrentApplication,
		EvidenceTypeDeploymentTimeline,
		EvidenceTypeInfrastructureEvents,
	})
	for _, requirement := range route.Requirements {
		if requirement.Subject.Kind == SubjectApplication && requirement.Subject.ID != "golf-mullet" {
			t.Fatalf("application subject=%+v", requirement.Subject)
		}
	}
}

func TestApplicationIncidentExplanationUsesHistoricalRoute(t *testing.T) {
	route := buildShadowInvestigationRoute(
		"Why has MyScheduler been failing recently?",
		testShadowRouterContext(),
	)
	if route.ID != RouteApplicationPerformance || route.Frame.Goal != GoalIncidentExplanation ||
		route.Frame.Temporal.Kind != TemporalNamedWindow || route.Frame.Temporal.NamedRange != "24h" ||
		len(route.Frame.Subjects) != 1 || route.Frame.Subjects[0].ID != "myscheduler" ||
		!hasDomain(route.Frame, DomainRuntime) {
		t.Fatalf("historical application incident route=%+v", route)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeCurrentApplication,
		EvidenceTypeApplicationHistory,
		EvidenceTypeServiceHistory,
		EvidenceTypeHostHistory,
		EvidenceTypeRuntimeFailures,
	})

	for _, question := range []string{
		"Why is MyScheduler failing?",
		"Why did MyScheduler fail?",
	} {
		decision := buildShadowInvestigationRoute(question, testShadowRouterContext())
		if decision.ID != RouteApplicationPerformance || decision.Frame.Goal != GoalIncidentExplanation {
			t.Fatalf("question=%q route=%+v", question, decision)
		}
	}

	current := buildShadowInvestigationRoute("Is MyScheduler healthy?", testShadowRouterContext())
	if current.ID != RouteApplicationCurrent {
		t.Fatalf("current application route=%+v", current)
	}
	deployment := buildShadowInvestigationRoute("Did the MyScheduler deployment cause the outage?", testShadowRouterContext())
	if deployment.ID != RouteDeploymentCorrelation {
		t.Fatalf("deployment correlation route=%+v", deployment)
	}
}

func TestApplicationRuntimeTrendUsesHistoricalRoute(t *testing.T) {
	const question = "Has MyScheduler had any failures in the last 24 hours?"
	route := buildShadowInvestigationRoute(question, testShadowRouterContext())
	if route.ID != RouteApplicationPerformance || route.Resolution != RouteResolutionSupported ||
		route.Frame.Goal != GoalTrend || route.Frame.Temporal.Kind != TemporalNamedWindow ||
		route.Frame.Temporal.NamedRange != "24h" || route.Frame.Ambiguity.Ambiguous ||
		len(route.Frame.Subjects) != 1 || route.Frame.Subjects[0].Kind != SubjectApplication ||
		route.Frame.Subjects[0].ID != "myscheduler" || !hasDomain(route.Frame, DomainApplication) ||
		!hasDomain(route.Frame, DomainRuntime) || len(route.Frame.Domains) != 2 ||
		!isApplicationRuntimeTrend(route.Frame) {

		t.Fatalf("application runtime trend route=%+v", route)
	}
	assertRequirementTypes(t, route, []EvidenceType{
		EvidenceTypeCurrentApplication,
		EvidenceTypeApplicationHistory,
		EvidenceTypeServiceHistory,
		EvidenceTypeHostHistory,
		EvidenceTypeRuntimeFailures,
	})
}

func TestApplicationRuntimeTrendPredicateUsesSetSemantics(t *testing.T) {
	for _, domains := range [][]EvidenceDomain{
		{DomainApplication, DomainRuntime},
		{DomainRuntime, DomainApplication},
		{DomainRuntime, DomainApplication, DomainRuntime},
	} {
		frame := QuestionFrame{Goal: GoalTrend, Domains: domains}
		if !isApplicationRuntimeTrend(frame) || unsupportedReason(frame) != "" ||
			selectSemanticRoute(frame) != RouteApplicationPerformance {

			t.Fatalf("application/runtime domains=%v were not supported consistently", domains)
		}
	}
}

func TestApplicationRuntimeTrendRejectsNonExactDomainSets(t *testing.T) {
	tests := []struct {
		name    string
		domains []EvidenceDomain
	}{
		{name: "runtime only", domains: []EvidenceDomain{DomainRuntime}},
		{name: "host runtime", domains: []EvidenceDomain{DomainPlatform, DomainRuntime}},
		{name: "application runtime database", domains: []EvidenceDomain{DomainApplication, DomainRuntime, DomainDatabase}},
		{name: "application runtime repository", domains: []EvidenceDomain{DomainApplication, DomainRuntime, DomainRepository}},
		{name: "application runtime deployment", domains: []EvidenceDomain{DomainApplication, DomainRuntime, DomainDeployment}},
		{name: "application runtime infrastructure", domains: []EvidenceDomain{DomainApplication, DomainRuntime, DomainInfrastructure}},
		{name: "application runtime platform", domains: []EvidenceDomain{DomainApplication, DomainRuntime, DomainPlatform}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			frame := QuestionFrame{Goal: GoalTrend, Domains: test.domains}
			if isApplicationRuntimeTrend(frame) {
				t.Fatalf("non-exact domains accepted: %v", test.domains)
			}
			if reason := unsupportedReason(frame); reason != "trend_not_supported_for_domains" {
				t.Fatalf("unsupported reason=%q domains=%v", reason, test.domains)
			}
			if route := selectSemanticRoute(frame); route != RouteUnresolved {
				t.Fatalf("unsupported domains=%v route=%q", test.domains, route)
			}
		})
	}
}

func TestExistingSupportedTrendRoutesRemainSupported(t *testing.T) {
	tests := []struct {
		name     string
		question string
		route    InvestigationRouteID
	}{
		{name: "application performance", question: "Show MyScheduler performance history", route: RouteApplicationPerformance},
		{name: "thermal", question: "Show Dell thermal history", route: RouteThermalInvestigation},
		{name: "recovery", question: "Show Dell restart history", route: RouteRestartInvestigation},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision := buildShadowInvestigationRoute(test.question, testShadowRouterContext())
			if decision.Frame.Goal != GoalTrend || decision.Resolution != RouteResolutionSupported ||
				decision.ID != test.route {

				t.Fatalf("existing trend route changed: %+v", decision)
			}
		})
	}
}

func TestRuntimeFailureMorphology(t *testing.T) {
	for _, form := range []string{"fail", "fails", "failed", "failing", "failure", "failures"} {
		frame := QuestionFrame{Domains: classifyEvidenceDomains("MyScheduler " + form)}
		if !hasDomain(frame, DomainRuntime) {
			t.Fatalf("failure form %q did not select runtime domain: %+v", form, frame.Domains)
		}
	}
}

func TestExactFactIsDistinctFromAssessment(t *testing.T) {
	exact := buildShadowInvestigationRoute("What commit is Golf Mullet running?", testShadowRouterContext())
	assessment := buildShadowInvestigationRoute("Is Golf Mullet healthy?", testShadowRouterContext())
	if exact.ID != RouteExactCurrentFact || exact.Frame.Goal != GoalExactFact || exact.Frame.Exactness != ExactnessExact {
		t.Fatalf("exact route=%+v", exact)
	}
	assertRequirementTypes(t, exact, []EvidenceType{EvidenceTypeCurrentDeployment})
	if assessment.ID != RouteApplicationCurrent || assessment.Frame.Goal != GoalCurrentAssessment || assessment.Frame.Exactness != ExactnessJudgment {
		t.Fatalf("assessment route=%+v", assessment)
	}
	if exact.ID == assessment.ID || exact.Frame.Exactness == assessment.Frame.Exactness {
		t.Fatalf("fact and judgment collapsed: exact=%+v assessment=%+v", exact, assessment)
	}
}

func TestAmbiguousSubjectsRemainExplicit(t *testing.T) {
	route := buildShadowInvestigationRoute("Is Golf Mullet or MiniDeploy healthy?", testShadowRouterContext())
	if !route.Frame.Ambiguity.Ambiguous || route.Frame.Ambiguity.Reason != "multiple_subjects" {
		t.Fatalf("ambiguity=%+v", route.Frame.Ambiguity)
	}
	if len(route.Frame.Ambiguity.Candidates) != 2 || route.ID != RouteUnresolved ||
		route.Resolution != RouteResolutionAmbiguous || len(route.Requirements) != 0 {

		t.Fatalf("ambiguous route=%+v", route)
	}
	unresolved := buildShadowInvestigationRoute("Is this app healthy?", ShadowRouterContext{Now: testShadowRouterContext().Now})
	if !unresolved.Frame.Ambiguity.Ambiguous || unresolved.Frame.Ambiguity.Reason != "unresolved_application_subject" || unresolved.ID != RouteUnresolved {
		t.Fatalf("unresolved application was not explicit: %+v", unresolved)
	}
}

func TestMultiSubjectComparisonIsExplicitlyUnsupported(t *testing.T) {
	for _, question := range []string{
		"Compare MyScheduler and Golf Mullet",
		"What is the difference between MyScheduler and Golf Mullet?",
	} {
		route := buildShadowInvestigationRoute(question, testShadowRouterContext())
		if route.Frame.Goal != GoalComparison || route.Frame.Ambiguity.Ambiguous {
			t.Fatalf("question=%q comparison frame=%+v", question, route.Frame)
		}
		if len(route.Frame.Subjects) != 2 ||
			route.Frame.Subjects[0].ID != "golf-mullet" ||
			route.Frame.Subjects[1].ID != "myscheduler" {

			t.Fatalf("question=%q comparison subjects=%+v", question, route.Frame.Subjects)
		}
		if route.ID != RouteUnresolved || route.Resolution != RouteResolutionUnsupported ||
			route.Reason != "comparison_not_supported" || len(route.Requirements) != 0 {

			t.Fatalf("question=%q comparison silently collapsed: %+v", question, route)
		}
	}
}

func TestUnsupportedApplicationTrendDoesNotDowngradeToCurrentState(t *testing.T) {
	route := buildShadowInvestigationRoute(
		"Show Golf Mullet application history",
		testShadowRouterContext(),
	)
	if route.Frame.Goal != GoalTrend || route.ID != RouteUnresolved ||
		route.Resolution != RouteResolutionUnsupported ||
		route.Reason != "trend_not_supported_for_domains" ||
		len(route.Requirements) != 0 {

		t.Fatalf("unsupported trend downgraded: %+v", route)
	}
}

func TestShadowRouterUsesOnlyBoundedConversationSubjects(t *testing.T) {
	context := ShadowRouterContext{
		Now: testShadowRouterContext().Now,
		ConversationSubjects: []EvidenceSubject{
			{Kind: SubjectApplication, ID: "golf-mullet", Name: "Golf Mullet"},
		},
	}
	route := buildShadowInvestigationRoute("Is it healthy?", context)
	if route.ID != RouteApplicationCurrent || len(route.Frame.Subjects) != 1 || route.Frame.Subjects[0].ID != "golf-mullet" {
		t.Fatalf("bounded conversation subject was not resolved: %+v", route)
	}

	context.ConversationSubjects = append(context.ConversationSubjects,
		EvidenceSubject{Kind: SubjectApplication, ID: "minideploy", Name: "MiniDeploy"},
	)
	ambiguous := buildShadowInvestigationRoute("Is it healthy?", context)
	if !ambiguous.Frame.Ambiguity.Ambiguous || ambiguous.ID != RouteUnresolved {
		t.Fatalf("multiple conversation subjects were guessed: %+v", ambiguous)
	}
}

func TestTemporalScopeParserDistinguishesSupportedWindows(t *testing.T) {
	now := testShadowRouterContext().Now
	cases := []struct {
		question  string
		kind      TemporalScopeKind
		rangeName string
	}{
		{"right now", TemporalNow, ""},
		{"today", TemporalToday, ""},
		{"yesterday", TemporalYesterday, ""},
		{"during the last hour", TemporalNamedWindow, "1h"},
		{"during the last 15 minutes", TemporalNamedWindow, "15m"},
		{"during the last 6 hours", TemporalNamedWindow, "6h"},
		{"during the last 24 hours", TemporalNamedWindow, "24h"},
		{"recent", TemporalNamedWindow, "24h"},
		{"recently", TemporalNamedWindow, "24h"},
		{"during the last 7 days", TemporalNamedWindow, "7d"},
		{"from 2026-09-21T10:00:00Z to 2026-09-21T12:00:00Z", TemporalExplicitWindow, ""},
		{"around incident 2026-09-21T11:00:00Z", TemporalIncidentCentered, ""},
	}
	for _, test := range cases {
		scope := parseTemporalScope(test.question, now, time.UTC)
		if scope.Kind != test.kind || scope.NamedRange != test.rangeName || !scope.Valid {
			t.Fatalf("question=%q scope=%+v want kind=%q range=%q", test.question, scope, test.kind, test.rangeName)
		}
	}
	tooLong := parseTemporalScope(
		"from 2026-09-01T00:00:00Z to 2026-09-09T00:00:00Z",
		now,
		time.UTC,
	)
	if tooLong.Kind != TemporalExplicitWindow || tooLong.Valid {
		t.Fatalf("over-retention window accepted: %+v", tooLong)
	}
	futureExplicit := parseTemporalScope(
		"from 2026-09-22T16:00:00Z to 2026-09-22T17:00:00Z",
		now,
		time.UTC,
	)
	if futureExplicit.Kind != TemporalExplicitWindow || futureExplicit.Valid {
		t.Fatalf("future explicit window accepted: %+v", futureExplicit)
	}
	nearNow := parseTemporalScope(
		"around incident 2026-09-22T16:00:00Z",
		now,
		time.UTC,
	)
	if !nearNow.Valid || nearNow.To == nil || !nearNow.To.Equal(now) ||
		nearNow.From == nil || !nearNow.From.Before(*nearNow.To) || nearNow.To.After(now) {

		t.Fatalf("near-now incident was not safely clamped: %+v", nearNow)
	}
	futureIncident := parseTemporalScope(
		"around incident 2026-09-22T17:00:00Z",
		now,
		time.UTC,
	)
	if futureIncident.Kind != TemporalIncidentCentered || futureIncident.Valid {
		t.Fatalf("future incident became historical evidence: %+v", futureIncident)
	}
	futureIncidentRoute := buildShadowInvestigationRoute(
		"Why did the Dell restart around incident 2026-09-22T17:00:00Z?",
		testShadowRouterContext(),
	)
	if futureIncidentRoute.ID != RouteUnresolved ||
		futureIncidentRoute.Resolution != RouteResolutionUnsupported ||
		futureIncidentRoute.Reason != "invalid_temporal_scope" ||
		len(futureIncidentRoute.Requirements) != 0 {

		t.Fatalf("future incident produced historical requirements: %+v", futureIncidentRoute)
	}
}

func TestSemanticRouteProfilesAreCompleteAndDeterministic(t *testing.T) {
	first := phase2SemanticRouteProfiles()
	second := phase2SemanticRouteProfiles()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("route profiles are not deterministic:\n%+v\n%+v", first, second)
	}
	want := []InvestigationRouteID{
		RouteExactCurrentFact,
		RouteCurrentPlatformHealth,
		RouteThermalInvestigation,
		RouteRestartInvestigation,
		RouteApplicationCurrent,
		RouteApplicationPerformance,
		RouteDeploymentCorrelation,
		RouteDatabaseInvestigation,
		RouteRepositoryInvestigation,
	}
	got := make([]InvestigationRouteID, 0, len(first))
	for _, profile := range first {
		got = append(got, profile.ID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("profiles=%v want %v", got, want)
	}
}

func TestShadowRouterIsAbsentFromProductionRequestPaths(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") || path == "investigation_router.go" {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			identifier, ok := call.Fun.(*ast.Ident)
			if ok && identifier.Name == "buildShadowInvestigationRoute" {
				t.Errorf("production path %s invokes Phase 2A shadow routing", path)
			}
			return true
		})
	}
}

func assertRequirementTypes(t *testing.T, route ShadowRouteDecision, want []EvidenceType) {
	t.Helper()
	got := make([]EvidenceType, 0, len(route.Requirements))
	for _, requirement := range route.Requirements {
		got = append(got, requirement.Type)
		if requirement.ID == "" || requirement.Round != InvestigationRoundInitial {
			t.Fatalf("incomplete requirement: %+v", requirement)
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("route=%q requirements=%v want %v", route.ID, got, want)
	}
}
