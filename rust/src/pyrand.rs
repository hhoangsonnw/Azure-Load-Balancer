use sha2::{Digest, Sha512};

const N: usize = 624;
const M: usize = 397;
const MATRIX_A: u32 = 0x9908_b0df;
const UPPER_MASK: u32 = 0x8000_0000;
const LOWER_MASK: u32 = 0x7fff_ffff;

#[derive(Clone)]
pub struct PyRandom {
    mt: [u32; N],
    index: usize,
}

impl PyRandom {
    pub fn from_u64(seed: u64) -> Self {
        let mut r = Self {
            mt: [0; N],
            index: N,
        };
        r.seed_u64(seed);
        r
    }

    #[allow(clippy::should_implement_trait)]
    pub fn from_str(seed: &str) -> Self {
        let mut r = Self {
            mt: [0; N],
            index: N,
        };
        r.seed_str(seed);
        r
    }

    fn init_genrand(&mut self, s: u32) {
        self.mt[0] = s;
        for i in 1..N {
            let prev = self.mt[i - 1];
            self.mt[i] = 1_812_433_253u32
                .wrapping_mul(prev ^ (prev >> 30))
                .wrapping_add(i as u32);
        }
        self.index = N;
    }

    fn init_by_array(&mut self, init_key: &[u32]) {
        self.init_genrand(19_650_218);
        let mut i: usize = 1;
        let mut j: usize = 0;
        let mut k = N.max(init_key.len());
        while k > 0 {
            let prev = self.mt[i - 1];
            self.mt[i] = (self.mt[i] ^ (prev ^ (prev >> 30)).wrapping_mul(1_664_525))
                .wrapping_add(init_key[j])
                .wrapping_add(j as u32);
            i += 1;
            j += 1;
            if i >= N {
                self.mt[0] = self.mt[N - 1];
                i = 1;
            }
            if j >= init_key.len() {
                j = 0;
            }
            k -= 1;
        }
        for _ in 1..N {
            let prev = self.mt[i - 1];
            self.mt[i] = (self.mt[i] ^ (prev ^ (prev >> 30)).wrapping_mul(1_566_083_941))
                .wrapping_sub(i as u32);
            i += 1;
            if i >= N {
                self.mt[0] = self.mt[N - 1];
                i = 1;
            }
        }
        self.mt[0] = 0x8000_0000;
    }

    pub fn seed_u64(&mut self, n: u64) {
        if n == 0 {
            self.init_by_array(&[0]);
            return;
        }
        let lo = (n & 0xffff_ffff) as u32;
        let hi = (n >> 32) as u32;
        if hi == 0 {
            self.init_by_array(&[lo]);
        } else {
            self.init_by_array(&[lo, hi]);
        }
    }

    pub fn seed_str(&mut self, s: &str) {
        // CPython random.Random.seed(str, version=2):
        // b = s.encode("utf-8") + sha512(s.encode("utf-8")).digest()
        // int.from_bytes(b, "big") -> split into little-endian u32 words.
        let utf8 = s.as_bytes();
        let digest = Sha512::digest(utf8);
        let mut combined = Vec::with_capacity(utf8.len() + digest.len());
        combined.extend_from_slice(utf8);
        combined.extend_from_slice(&digest);

        let mut words = Vec::with_capacity(combined.len().div_ceil(4));
        let mut end = combined.len();
        while end > 0 {
            let start = end.saturating_sub(4);
            let mut buf = [0u8; 4];
            let len = end - start;
            buf[4 - len..].copy_from_slice(&combined[start..end]);
            words.push(u32::from_be_bytes(buf));
            end = start;
        }
        while words.len() > 1 && words.last() == Some(&0) {
            words.pop();
        }
        if words.is_empty() {
            words.push(0);
        }
        self.init_by_array(&words);
    }

    pub fn genrand_int32(&mut self) -> u32 {
        const MAG01: [u32; 2] = [0, MATRIX_A];
        if self.index >= N {
            for kk in 0..(N - M) {
                let y = (self.mt[kk] & UPPER_MASK) | (self.mt[kk + 1] & LOWER_MASK);
                self.mt[kk] = self.mt[kk + M] ^ (y >> 1) ^ MAG01[(y & 1) as usize];
            }
            for kk in (N - M)..(N - 1) {
                let y = (self.mt[kk] & UPPER_MASK) | (self.mt[kk + 1] & LOWER_MASK);
                self.mt[kk] = self.mt[kk + M - N] ^ (y >> 1) ^ MAG01[(y & 1) as usize];
            }
            let y = (self.mt[N - 1] & UPPER_MASK) | (self.mt[0] & LOWER_MASK);
            self.mt[N - 1] = self.mt[M - 1] ^ (y >> 1) ^ MAG01[(y & 1) as usize];
            self.index = 0;
        }
        let mut y = self.mt[self.index];
        self.index += 1;
        y ^= y >> 11;
        y ^= (y << 7) & 0x9d2c_5680;
        y ^= (y << 15) & 0xefc6_0000;
        y ^= y >> 18;
        y
    }

    pub fn random(&mut self) -> f64 {
        let a = self.genrand_int32() >> 5;
        let b = self.genrand_int32() >> 6;
        ((a as f64) * 67_108_864.0 + (b as f64)) * (1.0 / 9_007_199_254_740_992.0)
    }

    pub fn uniform(&mut self, a: f64, b: f64) -> f64 {
        a + (b - a) * self.random()
    }

    pub fn getrandbits(&mut self, k: u32) -> u64 {
        if k == 0 {
            return 0;
        }
        assert!(k <= 64);
        if k <= 32 {
            (self.genrand_int32() >> (32 - k)) as u64
        } else {
            let lo = self.genrand_int32() as u64;
            let hi = (self.genrand_int32() >> (64 - k)) as u64;
            lo | (hi << 32)
        }
    }

    pub fn randbelow(&mut self, n: usize) -> usize {
        if n <= 1 {
            return 0;
        }
        let k = usize::BITS - n.leading_zeros();
        loop {
            let r = self.getrandbits(k) as usize;
            if r < n {
                return r;
            }
        }
    }

    pub fn shuffle<T>(&mut self, x: &mut [T]) {
        for i in (1..x.len()).rev() {
            let j = self.randbelow(i + 1);
            x.swap(i, j);
        }
    }
}

pub fn round_half_even_3(x: f64) -> f64 {
    (x * 1000.0).round_ties_even() / 1000.0
}
