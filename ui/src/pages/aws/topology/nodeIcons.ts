import type { ComponentType } from "react";
import {
  Activity,
  Bell,
  Boxes,
  Building2,
  Cloud,
  Container,
  Cpu,
  Database,
  FileCode,
  FolderTree,
  Globe,
  HardDrive,
  KeyRound,
  Layers,
  ListOrdered,
  Lock,
  Megaphone,
  Network,
  Package,
  Route,
  ScrollText,
  Server,
  Shield,
  Signpost,
  Split,
  Target,
  Unplug,
  User,
  Workflow,
  Zap,
  type LucideProps,
} from "lucide-react";
import type { TopologyNode } from "@/lib/awsEstate";

// The simple line icon a Topology card shows for its service or kind.

export type Icon = ComponentType<LucideProps>;

const BY_TYPE: Array<[RegExp, Icon]> = [
  [/transit-gateway|vpc-endpoint|network-interface|route-table/, Route],
  [/(^|:)vpc$|subnet/, Network],
  [/security-group|waf/, Shield],
  [/nat-gateway|internet-gateway/, Globe],
  [/load-?balancer/, Split],
  [/target-?group/, Target],
  [/distribution|cloudfront/, Globe],
  [/hosted-zone|dns|record|route53/, Signpost],
  [/instance|auto-scaling|node-group/, Server],
  [/function|lambda/, Zap],
  [/eks|ecs:cluster|(^|:)cluster$/, Boxes],
  [/ecs:service|(^|:)service$/, Container],
  [/task-definition/, FileCode],
  [/repository|ecr/, Package],
  [/db-|rds|table|dynamodb|cache/, Database],
  [/bucket|s3/, HardDrive],
  [/queue|sqs|stream|kinesis/, ListOrdered],
  [/topic|sns/, Megaphone],
  [/rule|event-bus|eventbridge|state-machine/, Workflow],
  [/api/, Cpu],
  [/role|user|iam/, User],
  [/key|kms/, KeyRound],
  [/secret/, Lock],
  [/alarm|health/, Bell],
  [/trail/, ScrollText],
  [/stack|application/, Layers],
];

/** The line icon for a resource type ("elasticloadbalancing:targetgroup", "ecs:service"). */
export function typeIcon(type = "", service = ""): Icon {
  const t = `${service ? `${service}:` : ""}${type}`.toLowerCase();
  for (const [re, icon] of BY_TYPE) if (re.test(t)) return icon;
  return Activity;
}

/** The icon for any Topology node. */
export function nodeIcon(n: TopologyNode): Icon {
  if (n.kind === "account") return n.label === "connected" || n.label === "same_org" ? (n.role === "hub" ? Network : Cloud) : Building2;
  if (n.kind === "group") return FolderTree;
  if (n.dangling || n.kind === "other") return n.type === "organization" ? Building2 : Unplug;
  return typeIcon(n.type, n.service);
}

