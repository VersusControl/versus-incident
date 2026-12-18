import { Suspense, lazy } from "react";
import { Navigate, Route, Routes, useParams } from "react-router-dom";
import { AuthGate } from "./lib/auth";
import {
  LEGACY_SYSTEM_PROMPT_REDIRECT,
  SYSTEM_PROMPT_PATH,
} from "./lib/systemPromptNav";
import { AppShell } from "./components/AppShell";
import { AgentRequiredRoute } from "./components/AgentRequiredRoute";
import { LandingRedirect } from "./components/AccessDenied";
import { SkCard } from "./components/Skeleton";
import { loadLazyModule } from "./lib/lazyModule";
import { AWS_REDIRECTS } from "./lib/awsEstate";
// Hot paths (the 3am set) stay in the main chunk:
import { NowPage } from "./pages/NowPage";
import { IncidentsPage } from "./pages/IncidentsPage";
import { IncidentDetailPage } from "./pages/IncidentDetailPage";
import { AnalysesListPage } from "./pages/AnalysesListPage";
import { AgentOverviewPage } from "./pages/AgentOverviewPage";
import { PatternsPage } from "./pages/PatternsPage";
import { DecisionsPage } from "./pages/DecisionsPage";
import { ServicesPage } from "./pages/ServicesPage";

// Cold paths load on demand (route-level splitting, no extra deps) —
// keeps the main chunk inside the ≤120KB gzip budget.
const AnalysisDetailPage = lazyPage(
  () => import("./pages/AnalysisDetailPage"),
  "AnalysisDetailPage",
);
const PatternDetailPage = lazyPage(
  () => import("./pages/PatternDetailPage"),
  "PatternDetailPage",
);
const DetectDetailPage = lazyPage(
  () => import("./pages/DetectDetailPage"),
  "DetectDetailPage",
);
const ShadowDetailPage = lazyPage(
  () => import("./pages/ShadowDetailPage"),
  "ShadowDetailPage",
);
const SystemPromptPage = lazyPage(
  () => import("./pages/SystemPromptPage"),
  "SystemPromptPage",
);
const RunbooksPage = lazyPage(() => import("./pages/RunbooksPage"), "RunbooksPage");
const ChatPage = lazyPage(() => import("./pages/ChatPage"), "ChatPage");
const AgentToolsPage = lazyPage(
  () => import("./pages/AgentToolsPage"),
  "AgentToolsPage",
);
const KubernetesPage = lazyPage(
  () => import("./pages/KubernetesPage"),
  "KubernetesPage",
);
const ServiceDetailPage = lazyPage(
  () => import("./pages/ServiceDetailPage"),
  "ServiceDetailPage",
);
const AwsSettingsPage = lazyPage(
  () => import("./pages/aws/AwsSettingsPage"),
  "AwsSettingsPage",
);
const AwsChangesPage = lazyPage(
  () => import("./pages/aws/changes/AwsChangesPage"),
  "AwsChangesPage",
);
const AwsOverviewPage = lazyPage(
  () => import("./pages/aws/overview/AwsOverviewPage"),
  "AwsOverviewPage",
);
const AwsTopologyPage = lazyPage(
  () => import("./pages/aws/topology/AwsTopologyPage"),
  "AwsTopologyPage",
);
const AwsResourcesPage = lazyPage(
  () => import("./pages/aws/resources/AwsResourcesPage"),
  "AwsResourcesPage",
);
const AwsCoveragePage = lazyPage(
  () => import("./pages/aws/coverage/AwsCoveragePage"),
  "AwsCoveragePage",
);
const AwsIssuesPage = lazyPage(
  () => import("./pages/aws/issues/AwsIssuesPage"),
  "AwsIssuesPage",
);
const AwsIssuePage = lazyPage(
  () => import("./pages/aws/issues/AwsIssuePage"),
  "AwsIssuePage",
);
const IssuesReportPage = lazyPage(
  () => import("./pages/aws/issues/IssuesReportPage"),
  "IssuesReportPage",
);
const AwsFinOpsPage = lazyPage(
  () => import("./pages/aws/finops/AwsFinOpsPage"),
  "AwsFinOpsPage",
);
const FinOpsIncreasePage = lazyPage(
  () => import("./pages/aws/finops/IncreaseDetail"),
  "IncreaseDetailPage",
);
const FinOpsReportPage = lazyPage(
  () => import("./pages/aws/finops/FinOpsReportPage"),
  "FinOpsReportPage",
);
const MetricsPage = lazyPage(
  () => import("./pages/LearnedSignalsView"),
  "MetricsPage",
);
const TracesPage = lazyPage(
  () => import("./pages/LearnedSignalsView"),
  "TracesPage",
);
const SLORecommendationsPage = lazyPage(
  () => import("./pages/SLORecommendationsPage"),
  "SLORecommendationsPage",
);
const AlertFatiguePage = lazyPage(
  () => import("./pages/AlertFatiguePage"),
  "AlertFatiguePage",
);
const PeoplePage = lazyPage(() => import("./pages/PeoplePage"), "PeoplePage");
const SettingsPage = lazyPage(() => import("./pages/SettingsPage"), "SettingsPage");
const AdminPage = lazyPage(() => import("./pages/AdminPage"), "AdminPage");

// lazyPage adapts our named-export pages to React.lazy and wraps them in a
// Suspense fallback that mirrors a loading card (no blank flash).
function lazyPage(
  loader: () => Promise<Record<string, unknown>>,
  name: string,
) {
  const L = lazy(async () => {
    const m = await loadLazyModule(loader, name);
    return { default: m[name] as React.ComponentType };
  });
  return function LazyRoute() {
    return (
      <Suspense
        fallback={
          <main className="flex-1 overflow-auto p-6">
            <SkCard lines={4} />
          </main>
        }
      >
        <L />
      </Suspense>
    );
  };
}

// Route map per UX_REDESIGN §3.3. Three zones (Respond / Agent / Manage) +
// a full set of legacy redirects so pre-redesign bookmarks and alert
// deep-links keep working (back-stack-integrity / deep-linking rules).
export default function App() {
  return (
    <AuthGate>
      <Routes>
        {/* Print layout: no app shell, light only. */}
        <Route path="/aws/finops/report" element={<FinOpsReportPage />} />
        <Route path="/aws/issues/report" element={<IssuesReportPage />} />
        <Route element={<AppShell />}>
          <Route index element={<LandingRedirect />} />

          {/* Respond */}
          <Route path="/now" element={<NowPage />} />
          <Route path="/incidents" element={<IncidentsPage />} />
          <Route path="/incidents/:id" element={<IncidentDetailPage />} />
          <Route path="/analyses" element={<AgentRequiredRoute title="Analyses"><AnalysesListPage /></AgentRequiredRoute>} />
          <Route
            path="/incidents/:id/analyses/:analysisId"
            element={<AgentRequiredRoute title="Analysis"><AnalysisDetailPage /></AgentRequiredRoute>}
          />

          {/* Agent */}
          <Route path="/agent" element={<AgentRequiredRoute title="Agent Overview"><AgentOverviewPage /></AgentRequiredRoute>} />
          <Route path="/agent/chat" element={<AgentRequiredRoute title="DevOps Agent"><ChatPage /></AgentRequiredRoute>} />
          <Route path="/agent/tools" element={<AgentToolsPage />} />
          <Route path="/agent/kubernetes" element={<KubernetesPage />} />
          <Route path="/aws/settings" element={<AwsSettingsPage />} />
          <Route path="/aws/changes" element={<AwsChangesPage />} />
          <Route path="/aws/finops" element={<AwsFinOpsPage />} />
          <Route path="/aws/finops/increases/:id" element={<FinOpsIncreasePage />} />
          <Route path="/aws/overview" element={<AwsOverviewPage />} />
          <Route path="/aws/issues" element={<AwsIssuesPage />} />
          <Route path="/aws/issues/:id" element={<AwsIssuePage />} />
          <Route path="/aws/topology" element={<AwsTopologyPage />} />
          <Route path="/aws/resources" element={<AwsResourcesPage />} />
          <Route path="/aws/coverage" element={<AwsCoveragePage />} />
          {AWS_REDIRECTS.map(([from, to]) => (
            <Route key={from} path={from} element={<Navigate to={to} replace />} />
          ))}
          <Route path="/agent/logs" element={<AgentRequiredRoute title="Logs"><PatternsPage /></AgentRequiredRoute>} />
          <Route path="/agent/logs/:id" element={<AgentRequiredRoute title="Log Pattern"><PatternDetailPage /></AgentRequiredRoute>} />
          <Route path="/agent/patterns/:id" element={<AgentRequiredRoute title="Log Pattern"><PatternDetailPage /></AgentRequiredRoute>} />
          <Route path="/agent/metrics" element={<AgentRequiredRoute title="Metrics"><MetricsPage /></AgentRequiredRoute>} />
          <Route path="/agent/traces" element={<AgentRequiredRoute title="Traces"><TracesPage /></AgentRequiredRoute>} />
          <Route path="/agent/slo" element={<AgentRequiredRoute title="SLIs / SLOs"><SLORecommendationsPage /></AgentRequiredRoute>} />
          <Route
            path="/agent/alert-fatigue"
            element={<AgentRequiredRoute title="Alert Fatigue"><AlertFatiguePage /></AgentRequiredRoute>}
          />
          <Route path="/agent/decisions" element={<AgentRequiredRoute title="Decisions"><DecisionsPage /></AgentRequiredRoute>} />
          <Route
            path={SYSTEM_PROMPT_PATH}
            element={<AgentRequiredRoute title="System Prompt"><SystemPromptPage /></AgentRequiredRoute>}
          />
          <Route
            path="/agent/decisions/detect/:id"
            element={<AgentRequiredRoute title="Detection"><DetectDetailPage /></AgentRequiredRoute>}
          />
          <Route
            path="/agent/decisions/shadow/:patternId"
            element={<AgentRequiredRoute title="Preview Decision"><ShadowDetailPage /></AgentRequiredRoute>}
          />
          <Route path="/agent/services" element={<AgentRequiredRoute title="Services"><ServicesPage /></AgentRequiredRoute>} />
          <Route
            path="/agent/services/:name"
            element={<AgentRequiredRoute title="Service"><ServiceDetailPage /></AgentRequiredRoute>}
          />
          <Route path="/agent/runbooks" element={<RunbooksPage />} />

          {/* Manage */}
          <Route path="/people" element={<PeoplePage />} />
          <Route path="/admin" element={<AdminPage />} />
          <Route path="/settings" element={<SettingsPage />} />

          {/* Legacy redirects (old IA → new homes) */}
          <Route path="/dashboard" element={<Navigate to="/now" replace />} />
          <Route path="/status" element={<Navigate to="/agent" replace />} />
          <Route path="/kubernetes" element={<Navigate to="/agent/kubernetes" replace />} />
          <Route
            path="/agent/patterns"
            element={<Navigate to="/agent/logs" replace />}
          />
          <Route
            path="/agent/baselines"
            element={<Navigate to="/agent/metrics" replace />}
          />
          <Route
            path="/patterns"
            element={<Navigate to="/agent/logs" replace />}
          />
          <Route path="/patterns/:id" element={<PatternIdRedirect />} />
          <Route
            path="/detect"
            element={<Navigate to="/agent/decisions?tab=detect" replace />}
          />
          <Route
            path={LEGACY_SYSTEM_PROMPT_REDIRECT}
            element={<Navigate to={SYSTEM_PROMPT_PATH} replace />}
          />
          <Route path="/detect/:id" element={<DetectIdRedirect />} />
          <Route
            path="/shadow"
            element={<Navigate to="/agent/decisions?tab=shadow" replace />}
          />
          <Route path="/shadow/:patternId" element={<ShadowIdRedirect />} />
          <Route
            path="/services"
            element={<Navigate to="/agent/services" replace />}
          />
          <Route
            path="/runbooks"
            element={<Navigate to="/agent/runbooks" replace />}
          />
          <Route
            path="/members"
            element={<Navigate to="/people?tab=members" replace />}
          />
          <Route
            path="/teams"
            element={<Navigate to="/people?tab=teams" replace />}
          />
          <Route
            path="/config/incidents"
            element={<Navigate to="/settings" replace />}
          />
          <Route
            path="/config/agent"
            element={<Navigate to="/settings?section=agent-runtime" replace />}
          />
          <Route
            path="/postmortems"
            element={<Navigate to="/analyses?tab=postmortems" replace />}
          />
          <Route
            path="/incidents/:id/analyses"
            element={<IncidentAnalysesRedirect />}
          />

          <Route path="*" element={<LandingRedirect />} />
        </Route>
      </Routes>
    </AuthGate>
  );
}

function PatternIdRedirect() {
  const { id } = useParams();
  return <Navigate to={`/agent/logs/${id}`} replace />;
}

function DetectIdRedirect() {
  const { id } = useParams();
  return <Navigate to={`/agent/decisions/detect/${id}`} replace />;
}

function ShadowIdRedirect() {
  const { patternId } = useParams();
  return <Navigate to={`/agent/decisions/shadow/${patternId}`} replace />;
}

function IncidentAnalysesRedirect() {
  const { id } = useParams();
  return <Navigate to={`/analyses?incident=${id}`} replace />;
}
