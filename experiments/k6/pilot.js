// PB-16 (AC-16, NFR-02, NFR-06): pilot load test with warmup and measurement scenarios.
// PB-47 / PB-24: weak-worker pilots with single-class or seeded E04 workloads.
// TARGET, RATE, WARMUP, DURATION, and VUS are required environment variables.
// PB-26 (E03): an optional HIGH_RATE turns `measure` into a spike: RATE for 60 s, HIGH_RATE for 60 s, RATE for 60 s,
// with 1 s linear ramps (k6 cannot step instantly). DURATION must then be 180s.
import http from 'k6/http';
import { scenario } from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';

const measuredSuccessfulRequests = new Counter('measured_successful_requests');
const measuredSuccessDuration = new Trend('measured_success_duration', true);
const requestClasses = ['light', 'cpu', 'io'];
const hostNetworkError = /network is unreachable|no route to host|no such host/i;
// Each VU logs at most one detail, even during a sustained outage.
let loggedHostNetworkError = false;
const minSuccess = __ENV.MIN_SUCCESS || '10000';
if (minSuccess !== '10000' && minSuccess !== '0') {
  throw new Error(`MIN_SUCCESS must be 10000 or 0: ${minSuccess}`);
}

const mix = __ENV.MIX || 'light';
let seed = 0;

if (mix === 'e04') {
  const rawSeed = __ENV.SEED !== undefined && __ENV.SEED !== '' ? __ENV.SEED : '1';
  if (!/^\d+$/.test(rawSeed)) {
    throw new Error(`SEED must be a non-negative integer: ${rawSeed}`);
  }
  const bigSeed = BigInt(rawSeed);
  const seedLow = Number(bigSeed & 0xffffffffn);
  const seedHigh = Number((bigSeed >> 32n) & 0xffffffffn);
  seed = (seedLow ^ Math.imul(seedHigh, 0x9e3779b9)) | 0;
} else if (!requestClasses.includes(mix)) {
  throw new Error(`Unsupported MIX: ${mix}`);
}

function getEndpoint(i) {
  if (mix !== 'e04') {
    return '/' + mix;
  }
  let h = Math.imul(i ^ 0xdeadbeef, 0x85ebca6b) ^ Math.imul(seed ^ 0x12345678, 0xc2b2ae35);
  h = Math.imul(h ^ (h >>> 16), 0x85ebca6b);
  h = Math.imul(h ^ (h >>> 13), 0xc2b2ae35);
  const u = ((h ^ (h >>> 16)) >>> 0) / 4294967296;
  if (u < 0.70) {
    return '/light';
  }
  if (u < 0.90) {
    return '/cpu';
  }
  return '/io';
}

export const options = {
  scenarios: {
    warmup: {
      executor: 'constant-arrival-rate',
      rate: Number(__ENV.RATE),
      timeUnit: '1s',
      duration: __ENV.WARMUP,
      preAllocatedVUs: Number(__ENV.VUS),
    },
    measure: {
      executor: 'constant-arrival-rate',
      rate: Number(__ENV.RATE),
      timeUnit: '1s',
      startTime: __ENV.WARMUP,
      duration: __ENV.DURATION,
      preAllocatedVUs: Number(__ENV.VUS),
    },
  },
  thresholds: {
    measured_successful_requests: ['count>=10000'],
    measured_success_duration: ['p(99)>=0'],
    dropped_iterations: ['count>=0'],
    'http_reqs{scenario:measure}': ['count>=0'],
    'http_req_duration{scenario:measure}': ['p(99)>=0'],
    'http_req_failed{scenario:measure}': ['rate>=0'],
    'dropped_iterations{scenario:measure}': ['count>=0'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(50)', 'p(95)', 'p(99)'],
};

if (minSuccess === '0') {
  options.thresholds.measured_successful_requests = ['count>=0'];
}
for (const name of requestClasses) {
  options.thresholds[`measured_successful_requests{class:${name}}`] = ['count>=0'];
  options.thresholds[`measured_success_duration{class:${name}}`] = ['p(99)>=0'];
}

// The step windows are seconds since `measure` starts: low1 [0,60), high [60,120), low2 [120,180).
const spike = Boolean(__ENV.HIGH_RATE);
const steps = ['low1', 'high', 'low2'];
let stepAttempts, stepSuccesses, stepSuccessDuration;
if (spike) {
  const low = Number(__ENV.RATE);
  const high = Number(__ENV.HIGH_RATE);
  options.scenarios.measure = {
    executor: 'ramping-arrival-rate',
    startRate: low,
    timeUnit: '1s',
    startTime: __ENV.WARMUP,
    preAllocatedVUs: Number(__ENV.VUS),
    stages: [
      { duration: '60s', target: low },
      { duration: '1s', target: high },
      { duration: '59s', target: high },
      { duration: '1s', target: low },
      { duration: '59s', target: low },
    ],
  };
  stepAttempts = new Counter('step_attempts');
  stepSuccesses = new Counter('step_successes');
  stepSuccessDuration = new Trend('step_success_duration', true);
  for (const step of steps) {
    options.thresholds[`step_attempts{step:${step}}`] = ['count>=0'];
    options.thresholds[`step_successes{step:${step}}`] = ['count>=0'];
    options.thresholds[`step_success_duration{step:${step}}`] = ['p(99)>=0'];
  }
}

export default function () {
  if (scenario.name === 'measure' && scenario.iterationInTest === 0) {
    console.log('measure_start');
  }
  const endpoint = getEndpoint(scenario.iterationInTest);
  // The step is the window in which the request started.
  const step = spike && scenario.name === 'measure' ? steps[Math.min(2, Math.floor((Date.now() - scenario.startTime) / 60000))] : null;
  const res = http.get(__ENV.TARGET + endpoint);
  if (!loggedHostNetworkError && res.status === 0 && hostNetworkError.test(res.error)) {
    console.error(res.error);
    loggedHostNetworkError = true;
  }
  if (scenario.name === 'measure' && res.status === 200) {
    const tags = { class: endpoint.slice(1) };
    measuredSuccessfulRequests.add(1, tags);
    measuredSuccessDuration.add(res.timings.duration, tags);
  }
  if (step) {
    stepAttempts.add(1, { step });
    if (res.status === 200) {
      stepSuccesses.add(1, { step });
      stepSuccessDuration.add(res.timings.duration, { step });
    }
  }
}
