type JSONRecord = Record<string, unknown>;
type Validator<T> = (value: unknown) => value is T;

async function request(path: string, options?: RequestInit): Promise<Response> {
  const response = await fetch("/admin/api/" + path, options);
  if (!response.ok) {
    throw new Error((await response.text()).trim() || "The request failed.");
  }
  return response;
}

export async function send(path: string, options: RequestInit): Promise<void> {
  await request(path, options);
}

export async function readJSON<T>(
  path: string,
  validate: Validator<T>,
  options?: RequestInit,
): Promise<T> {
  const response = await request(path, options);
  const value: unknown = await response.json();
  if (!validate(value))
    throw new Error("The server returned an unexpected response.");
  return value;
}

function isRecord(value: unknown): value is JSONRecord {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isString(value: unknown): value is string {
  return typeof value === "string";
}

function isNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

function isArray<T>(value: unknown, validate: Validator<T>): value is T[] {
  return Array.isArray(value) && value.every(validate);
}

export interface ActivitySummary {
  date: string;
  distanceKm: number;
}

function isSummary(value: unknown): value is ActivitySummary & JSONRecord {
  return (
    isRecord(value) && isString(value["date"]) && isNumber(value["distanceKm"])
  );
}

interface ActivitySource {
  file: string;
  type: string;
}

function isSource(value: unknown): value is ActivitySource {
  return isRecord(value) && isString(value["file"]) && isString(value["type"]);
}

export interface ListedActivity extends ActivitySummary {
  id: string;
  kind: string;
  title: string;
  hidden: boolean;
  deleted: boolean;
  hasRoute: boolean;
  sources: ActivitySource[];
}

function isListedActivity(value: unknown): value is ListedActivity {
  return (
    isSummary(value) &&
    isString(value["id"]) &&
    isString(value["kind"]) &&
    isString(value["title"]) &&
    typeof value["hidden"] === "boolean" &&
    typeof value["deleted"] === "boolean" &&
    typeof value["hasRoute"] === "boolean" &&
    isArray(value["sources"], isSource)
  );
}

export interface ActivityPage {
  items: ListedActivity[];
  kinds: string[];
  years: number[];
  timeZone: string;
  page: number;
  pages: number;
  limit: number;
  total: number;
}

export function isActivityPage(value: unknown): value is ActivityPage {
  return (
    isRecord(value) &&
    isArray(value["items"], isListedActivity) &&
    isArray(value["kinds"], isString) &&
    isArray(value["years"], isNumber) &&
    isString(value["timeZone"]) &&
    isNumber(value["page"]) &&
    isNumber(value["pages"]) &&
    isNumber(value["limit"]) &&
    isNumber(value["total"])
  );
}

type Point = [longitude: number, latitude: number];
export type Route = [Point, Point, ...Point[]];

function isPoint(value: unknown): value is Point {
  return isArray(value, isNumber) && value.length === 2;
}

export interface ActivityRace {
  name: string;
  url?: string;
}

function isActivityRace(value: unknown): value is ActivityRace {
  return (
    isRecord(value) &&
    isString(value["name"]) &&
    (value["url"] === undefined || isString(value["url"]))
  );
}

interface DetailedActivity extends ActivitySummary {
  title: string;
  durationMinutes: number;
  ascentMeters?: number;
  race?: ActivityRace;
  route?: Route;
}

function isDetailedActivity(value: unknown): value is DetailedActivity {
  if (!isSummary(value)) return false;
  const route = value["route"];
  return (
    isString(value["title"]) &&
    isNumber(value["durationMinutes"]) &&
    (value["ascentMeters"] === undefined || isNumber(value["ascentMeters"])) &&
    (value["race"] === undefined || isActivityRace(value["race"])) &&
    (route === undefined || (isArray(route, isPoint) && route.length >= 2))
  );
}

interface ActivityDetail {
  activity: DetailedActivity;
  timeZone: string;
  deleted?: boolean;
}

export function isActivityDetail(value: unknown): value is ActivityDetail {
  return (
    isRecord(value) &&
    isDetailedActivity(value["activity"]) &&
    isString(value["timeZone"]) &&
    (value["deleted"] === undefined || typeof value["deleted"] === "boolean")
  );
}

interface Candidate extends ActivitySummary {
  id: string;
}

function isCandidate(value: unknown): value is Candidate {
  return isSummary(value) && isString(value["id"]);
}

interface PreviewActivity {
  name: string;
  key: string;
  activity: ActivitySummary;
  duplicate: boolean;
  metadataUpdate?: boolean;
  sameStart?: Candidate;
  matches: Candidate[] | null;
}

function isPreviewActivity(value: unknown): value is PreviewActivity {
  return (
    isRecord(value) &&
    isString(value["name"]) &&
    isString(value["key"]) &&
    isSummary(value["activity"]) &&
    typeof value["duplicate"] === "boolean" &&
    (value["metadataUpdate"] === undefined ||
      typeof value["metadataUpdate"] === "boolean") &&
    (value["sameStart"] === undefined || isCandidate(value["sameStart"])) &&
    (value["matches"] === null || isArray(value["matches"], isCandidate))
  );
}

interface ImportProblem {
  name: string;
  message: string;
}

function isImportProblem(value: unknown): value is ImportProblem {
  return (
    isRecord(value) && isString(value["name"]) && isString(value["message"])
  );
}

export interface ImportPreview {
  activities: PreviewActivity[];
  problems: ImportProblem[];
}

export function isImportPreview(value: unknown): value is ImportPreview {
  return (
    isRecord(value) &&
    isArray(value["activities"], isPreviewActivity) &&
    isArray(value["problems"], isImportProblem)
  );
}

export function isImportID(value: unknown): value is { id: string } {
  return isRecord(value) && isString(value["id"]);
}

interface ImportStatus {
  id: string;
  state: "pending" | "complete" | "failed";
  message?: string;
}

export function isImportStatus(value: unknown): value is ImportStatus {
  if (!isRecord(value)) return false;
  const state = value["state"];
  return (
    isString(value["id"]) &&
    (state === "pending" || state === "complete" || state === "failed") &&
    (value["message"] === undefined || isString(value["message"]))
  );
}

export function isArchiveBackfillStatus(
  value: unknown,
): value is ImportStatus | null {
  return value === null || isImportStatus(value);
}

interface SessionStatus {
  signedIn: boolean;
  enrolled: boolean;
  canBootstrap: boolean;
  blogDeployment: boolean;
  archiveBackfill: boolean;
}

export function isSessionStatus(value: unknown): value is SessionStatus {
  return (
    isRecord(value) &&
    typeof value["signedIn"] === "boolean" &&
    typeof value["enrolled"] === "boolean" &&
    typeof value["canBootstrap"] === "boolean" &&
    typeof value["blogDeployment"] === "boolean" &&
    typeof value["archiveBackfill"] === "boolean"
  );
}

export function isBlogDeployment(
  value: unknown,
): value is { runURL: string | null } {
  return (
    isRecord(value) &&
    (value["runURL"] === null ||
      (isString(value["runURL"]) &&
        /^https:\/\/github\.com\/[\w.-]+\/[\w.-]+\/actions\/runs\/\d+$/.test(
          value["runURL"],
        )))
  );
}

export function isLoginOptions(
  value: unknown,
): value is { publicKey: PublicKeyCredentialRequestOptionsJSON } {
  return (
    isRecord(value) &&
    isRecord(value["publicKey"]) &&
    isString(value["publicKey"]["challenge"])
  );
}

export function isRegistrationOptions(
  value: unknown,
): value is { publicKey: PublicKeyCredentialCreationOptionsJSON } {
  if (!isLoginOptions(value)) return false;
  const options: unknown = value.publicKey;
  if (!isRecord(options)) return false;
  const rp = options["rp"];
  const user = options["user"];
  // The browser validates the remaining optional WebAuthn fields when parsing.
  return (
    isRecord(rp) &&
    isString(rp["name"]) &&
    isRecord(user) &&
    isString(user["id"]) &&
    isString(user["name"]) &&
    isString(user["displayName"]) &&
    Array.isArray(options["pubKeyCredParams"])
  );
}
