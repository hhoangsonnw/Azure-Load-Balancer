// PB-13 (AC-13, NFR-01): fixed arrival rate against the lab proxy.
// RATE (requests per second), DURATION (for example 30s) and VUS are required:
// no document sets them (OQ-35).
import http from 'k6/http';

export const options = {
  scenarios: {
    light: {
      executor: 'constant-arrival-rate',
      rate: Number(__ENV.RATE),
      timeUnit: '1s',
      duration: __ENV.DURATION,
      preAllocatedVUs: Number(__ENV.VUS),
    },
  },
  // Always true: it makes k6 report dropped_iterations even when the count is 0.
  thresholds: { dropped_iterations: ['count>=0'] },
};

export default function () {
  http.get('http://127.0.0.1:18080/light');
}
