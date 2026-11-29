// PB-16 (AC-16, NFR-02, NFR-06): pilot load test with warmup and measurement scenarios.
// TARGET, RATE, WARMUP, DURATION, and VUS are required environment variables.
import http from 'k6/http';
import { scenario } from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';

const measuredSuccessfulRequests = new Counter('measured_successful_requests');
const measuredSuccessDuration = new Trend('measured_success_duration', true);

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

export default function () {
  if (scenario.name === 'measure' && scenario.iterationInTest === 0) {
    console.log('measure_start');
  }
  const res = http.get(__ENV.TARGET + '/light');
  if (scenario.name === 'measure' && res.status === 200) {
    measuredSuccessfulRequests.add(1);
    measuredSuccessDuration.add(res.timings.duration);
  }
}
