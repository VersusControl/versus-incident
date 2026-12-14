import { Box, Boxes, Unplug, CalendarClock, Container, Copy, Database, DoorOpen, FileCode, FolderTree, Gauge, Globe, HardDrive, KeyRound, Layers, Network, Play, Route, Server, Shapes, Shield, User } from "lucide-react";
import type { Icon } from "@/components/topology/MapNode";
import { isOtherNamespaces, type KubernetesTopologyCard } from "@/lib/kubernetesTopologyApi";
import { soleKind } from "./cardText";

// The line icon a Topology card shows for its Kubernetes kind.

const BY_KIND: Record<string, Icon> = {
  Namespace: FolderTree,
  App: Boxes,
  Deployment: Layers,
  StatefulSet: Database,
  DaemonSet: Server,
  ReplicaSet: Copy,
  Pod: Box,
  Job: Play,
  CronJob: CalendarClock,
  Service: Network,
  Ingress: Globe,
  Gateway: DoorOpen,
  HTTPRoute: Route,
  ConfigMap: FileCode,
  Secret: KeyRound,
  PersistentVolumeClaim: HardDrive,
  HorizontalPodAutoscaler: Gauge,
  ServiceAccount: User,
  NetworkPolicy: Shield,
  Node: Container,
};

export function kindIcon(kind: string): Icon {
  return BY_KIND[kind] ?? Shapes;
}

/** The icon for any Topology card. */
export function cardIcon(c: KubernetesTopologyCard): Icon {
  if (isOtherNamespaces(c)) return Unplug;
  if (c.type === "namespace") return BY_KIND.Namespace;
  if (c.type === "group") return kindIcon(soleKind(c) ?? "App");
  if (c.type === "shared_config") return BY_KIND.ConfigMap;
  return kindIcon(c.kind ?? "");
}
