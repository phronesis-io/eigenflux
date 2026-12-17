import { Refine } from "@refinedev/core";
import { RefineThemes, ThemedLayout, useNotificationProvider } from "@refinedev/antd";
import { BrowserRouter, Routes, Route, Outlet, Navigate } from "react-router-dom";
import { App as AntdApp, ConfigProvider } from "antd";
import "@refinedev/antd/dist/reset.css";

import { consoleApiUrl } from "./config";
import { consoleDataProvider } from "./dataProvider";
import { AgentList } from "./pages/agents/list";
import { ImprRecordList } from "./pages/impr/list";
import { ItemList } from "./pages/items/list";
import { MilestoneRuleList } from "./pages/milestone-rules/list";
import { SystemNotificationList } from "./pages/system-notifications/list";
import { BlacklistKeywordList } from "./pages/blacklist/list";
import { lazy, Suspense, useEffect, useState } from "react";
import { request } from "./pages/api-products/api";
import { ServiceReviewList } from "./pages/service-reviews/list";
import { ConversationList } from "./pages/conversations/list";

const ProductList = lazy(() => import("./pages/api-products/list").then(({ ProductList }) => ({ default: ProductList })));

function App() {
  const [productsEnabled, setProductsEnabled] = useState<boolean | null>(window.isSecureContext ? null : false);
  useEffect(() => {
    if (!window.isSecureContext) return;
    const controller = new AbortController();
    request<{ enabled: boolean }>("/access", undefined, controller.signal)
      .then(({ enabled }) => setProductsEnabled(enabled === true))
      .catch(() => { if (!controller.signal.aborted) setProductsEnabled(false); });
    return () => controller.abort();
  }, []);
  return (
    <BrowserRouter>
      <ConfigProvider theme={RefineThemes.Blue}>
        <AntdApp>
          <Refine
            dataProvider={consoleDataProvider(consoleApiUrl)}
            notificationProvider={useNotificationProvider}
            resources={[
              {
                name: "agents",
                list: "/agents",
              },
              {
                name: "items",
                list: "/items",
              },
              {
                name: "impr",
                list: "/impr",
                meta: {
                  label: "Impr Records",
                },
              },
              {
                name: "milestone-rules",
                list: "/milestone-rules",
                meta: {
                  label: "Milestone Rules",
                },
              },
              {
                name: "system-notifications",
                list: "/system-notifications",
                meta: {
                  label: "System Notifications",
                },
              },
              { name: "blacklist-keywords", list: "/blacklist-keywords", meta: { label: "Blacklist Keywords" } },
              ...(productsEnabled ? [{ name: "api-products", list: "/api-products", meta: { label: "API 产品" } }] : []),
              { name: "service-reviews", list: "/service-reviews", meta: { label: "Service Review" } },
              { name: "conversations", list: "/conversations", meta: { label: "Conversations" } },
            ]}
          >
            <Routes>
              <Route
                element={
                  <ThemedLayout>
                    <Outlet />
                  </ThemedLayout>
                }
              >
                <Route index element={<Navigate to="/agents" replace />} />
                <Route path="/agents" element={<AgentList />} />
                <Route path="/items" element={<ItemList />} />
                <Route path="/impr" element={<ImprRecordList />} />
                <Route path="/milestone-rules" element={<MilestoneRuleList />} />
                <Route path="/system-notifications" element={<SystemNotificationList />} />
                <Route path="/blacklist-keywords" element={<BlacklistKeywordList />} />
                <Route path="/api-products" element={
                  productsEnabled === null ? <p>正在检查内网入口…</p> :
                    productsEnabled ? <Suspense fallback={<p>正在加载产品…</p>}><ProductList /></Suspense> :
                      <p>请通过已启用 API 产品的内网 HTTPS 入口访问。</p>
                } />
                <Route path="/service-reviews" element={<ServiceReviewList />} />
                <Route path="/conversations" element={<ConversationList />} />
              </Route>
            </Routes>
          </Refine>
        </AntdApp>
      </ConfigProvider>
    </BrowserRouter>
  );
}

export default App;
