# Changelog

## [2.42.1](https://github.com/supatype/server/compare/v2.42.0...v2.42.1) (2027-01-02)


### Bug Fixes

* **appmcp:** remember a working API key for 10 seconds, not 30 ([#322](https://github.com/supatype/server/issues/322)) ([834798e](https://github.com/supatype/server/commit/834798e59c49c0a1b6efe92dddb6470ce3471e8e))

## [2.42.0](https://github.com/supatype/server/compare/v2.41.0...v2.42.0) (2027-01-02)


### Features

* **hooks:** send very large saves from a stored queue ([#320](https://github.com/supatype/server/issues/320)) ([7617e02](https://github.com/supatype/server/commit/7617e02532888f5ab5ec7395ebcdae1f32ca3767))


### Bug Fixes

* **admin:** read the key setting the same way in every mode ([#319](https://github.com/supatype/server/issues/319)) ([e7761f7](https://github.com/supatype/server/commit/e7761f78211246eca45ccb290a059215762bde8f))

## [2.41.0](https://github.com/supatype/server/compare/v2.40.1...v2.41.0) (2027-01-01)


### Features

* **emails:** let a condition say more than "equals" ([#317](https://github.com/supatype/server/issues/317)) ([f88a6f3](https://github.com/supatype/server/commit/f88a6f349f0d91e9c3961cfbd4347c5fafe279f9))
* **emails:** send the emails a schema declares when a record changes ([#312](https://github.com/supatype/server/issues/312)) ([b93ab90](https://github.com/supatype/server/commit/b93ab90022f75b773ad9182f4ae59127ffb93098))

## [2.40.1](https://github.com/supatype/server/compare/v2.40.0...v2.40.1) (2027-01-01)


### Bug Fixes

* **auth:** S256-only PKCE, accurate scope list, and discovery addresses on custom domains ([#315](https://github.com/supatype/server/issues/315)) ([3106532](https://github.com/supatype/server/commit/31065320a763bf92847cae0842cbbdcd4b091f97))

## [2.40.0](https://github.com/supatype/server/compare/v2.39.2...v2.40.0) (2027-01-01)


### Features

* **emailrender:** draw emails from a saved design ([#307](https://github.com/supatype/server/issues/307)) ([f828902](https://github.com/supatype/server/commit/f8289028e3505e3deb64bf21c4d4eafee53a4c61))
* **emails:** keep email designs with drafts and history ([#308](https://github.com/supatype/server/issues/308)) ([71af3ca](https://github.com/supatype/server/commit/71af3ca3bed631947d697c7ab69befe2132003ed))
* **hooks:** send a large save to an after hook in parts ([#314](https://github.com/supatype/server/issues/314)) ([4df16ee](https://github.com/supatype/server/commit/4df16ee952cd1d141ca93cea1bc142b22179826f))
* **mail:** send one email and report what happened ([#309](https://github.com/supatype/server/issues/309)) ([d66b39f](https://github.com/supatype/server/commit/d66b39fa8ac4459c71bd9713fc8bc69a539045b8))

## [2.39.2](https://github.com/supatype/server/compare/v2.39.1...v2.39.2) (2027-01-01)


### Bug Fixes

* **hooks:** give previous() the rows a Studio editor's write changes ([#304](https://github.com/supatype/server/issues/304)) ([7e6835f](https://github.com/supatype/server/commit/7e6835f63705ed0e46d1990421189121a79b2018))
* **rest:** let the catalogue check run on Postgres again ([#306](https://github.com/supatype/server/issues/306)) ([3cca362](https://github.com/supatype/server/commit/3cca36266b09a9acb8151f9e5ff1df29b3c1cc3a))

## [2.39.1](https://github.com/supatype/server/compare/v2.39.0...v2.39.1) (2026-12-31)


### Bug Fixes

* **gateway:** check api key id claims against the tenant list ([#302](https://github.com/supatype/server/issues/302)) ([1548178](https://github.com/supatype/server/commit/15481784d491f2e2e622d45f7ef8f07b10cc02b4))

## [2.39.0](https://github.com/supatype/server/compare/v2.38.1...v2.39.0) (2026-12-31)


### Features

* **app-mcp:** let calls wait for a turn instead of refusing them ([#292](https://github.com/supatype/server/issues/292)) ([13d1316](https://github.com/supatype/server/commit/13d1316c699a1168dd7988c86ceb9b1cdff74914))

## [2.38.1](https://github.com/supatype/server/compare/v2.38.0...v2.38.1) (2026-12-31)


### Bug Fixes

* **auth:** confirm provider email only when it matches the stored address ([#296](https://github.com/supatype/server/issues/296)) ([367395b](https://github.com/supatype/server/commit/367395bc014fbcd225c0192bca8d302a9fd7cfc3))
* **mcp:** mark the setting update tool as destructive ([#298](https://github.com/supatype/server/issues/298)) ([fcb7dc4](https://github.com/supatype/server/commit/fcb7dc458802a8d0d16524bd790a2658995fd3ff))
* **server:** validate REST request envelopes and refine cache invalidation ([#297](https://github.com/supatype/server/issues/297)) ([a997d9e](https://github.com/supatype/server/commit/a997d9e04b8d0a91c341b27a9e2952efa7e4e7b9))

## [2.38.0](https://github.com/supatype/server/compare/v2.37.0...v2.38.0) (2026-12-30)


### Features

* **auth:** apply authorized addresses to every email, and let realtime ask which sessions are live ([#294](https://github.com/supatype/server/issues/294)) ([b9ca6a2](https://github.com/supatype/server/commit/b9ca6a2875835a85ae5d30ea5c1263e4195eea0e))

## [2.37.0](https://github.com/supatype/server/compare/v2.36.1...v2.37.0) (2026-12-30)


### Features

* **auth:** lock email wording when the platform says so ([#288](https://github.com/supatype/server/issues/288)) ([81570a3](https://github.com/supatype/server/commit/81570a332378f4b9aebc78258be8bfde42c56e5a))
* **mcp:** offer the app builder's tools where a deployment asks for them ([#290](https://github.com/supatype/server/issues/290)) ([e5b6d55](https://github.com/supatype/server/commit/e5b6d5591ef5642fa083ff78ffa67e77a6ad2588))
* **site:** put a Supatype line on hosted sites where the manifest asks ([#289](https://github.com/supatype/server/issues/289)) ([66f10fa](https://github.com/supatype/server/commit/66f10fa308f9504b5ae9244feeb641f42d536e4d))


### Bug Fixes

* **oauth:** one redirect URI rule for registration, update and use ([#291](https://github.com/supatype/server/issues/291)) ([1684c29](https://github.com/supatype/server/commit/1684c293c283eaaa252dedd6f493208f7181f52f))

## [2.36.1](https://github.com/supatype/server/compare/v2.36.0...v2.36.1) (2026-12-30)


### Bug Fixes

* **mcp:** drop expired cache entries, and size the Go heap to the container ([#285](https://github.com/supatype/server/issues/285)) ([7713cab](https://github.com/supatype/server/commit/7713cab589e78fcf9bc8276f01635570e57c1d91))

## [2.36.0](https://github.com/supatype/server/compare/v2.35.1...v2.36.0) (2026-12-29)


### Features

* **storage:** require an opt-in for the deprecated local filesystem store ([#279](https://github.com/supatype/server/issues/279)) ([fb6c4f1](https://github.com/supatype/server/commit/fb6c4f1a8d22d3dc4c9f485732d3b6328256f8a7))

## [2.35.1](https://github.com/supatype/server/compare/v2.35.0...v2.35.1) (2026-12-29)


### Bug Fixes

* **auth:** treat a Microsoft email without xms_edov as unverified ([#281](https://github.com/supatype/server/issues/281)) ([a81cbf9](https://github.com/supatype/server/commit/a81cbf97dbf12d2226afb29602cbba16eb8f177d))

## [2.35.0](https://github.com/supatype/server/compare/v2.34.2...v2.35.0) (2026-12-29)


### Features

* answer on a custom domain with that domain's own address ([#277](https://github.com/supatype/server/issues/277)) ([d4be885](https://github.com/supatype/server/commit/d4be8853d9e8fbf98e8efa0e1129868619dfa01b))


### Bug Fixes

* **auth:** allow local identity providers in dev mode ([#280](https://github.com/supatype/server/issues/280)) ([bf4aee9](https://github.com/supatype/server/commit/bf4aee9263d1e1727456be93fb150aad1d6a1653))
* **db:** fail Postgres connections to a dead machine in seconds ([#269](https://github.com/supatype/server/issues/269)) ([a25a156](https://github.com/supatype/server/commit/a25a156acf86e1b0792e9e15b5aa6c590d6d0d99))

## [2.34.2](https://github.com/supatype/server/compare/v2.34.1...v2.34.2) (2026-12-29)


### Bug Fixes

* **api:** scope rest cache by verified claims and validate env values ([#274](https://github.com/supatype/server/issues/274)) ([46a2d6f](https://github.com/supatype/server/commit/46a2d6f6f97e18cc6b80ae8b01d0064f95590029))
* **auth:** validate outbound provider and hook endpoints ([#273](https://github.com/supatype/server/issues/273)) ([6c5aeef](https://github.com/supatype/server/commit/6c5aeefa3e166162ca7a2c707a35f73874857bad))

## [2.34.1](https://github.com/supatype/server/compare/v2.34.0...v2.34.1) (2026-12-29)


### Bug Fixes

* **keyspace:** carry the site rebuild settings to managed gateways ([#271](https://github.com/supatype/server/issues/271)) ([1f2cb1d](https://github.com/supatype/server/commit/1f2cb1d07d1a57a3595426e2a6c1fbe4a3ba7b54))

## [2.34.0](https://github.com/supatype/server/compare/v2.33.1...v2.34.0) (2026-12-28)


### Features

* **functions:** sign the server's own calls to the functions worker ([#264](https://github.com/supatype/server/issues/264)) ([0e9062a](https://github.com/supatype/server/commit/0e9062a83ab32249791ad5b2a08becc5e56bb5c2))

## [2.33.1](https://github.com/supatype/server/compare/v2.33.0...v2.33.1) (2026-12-28)


### Bug Fixes

* **app-mcp:** keep serving tools while the runtime switch cannot be read ([#267](https://github.com/supatype/server/issues/267)) ([c456f10](https://github.com/supatype/server/commit/c456f1069fbc45e80b085ef29653669ae592776d))
* **server:** let go of idle database connections when told to stop ([#266](https://github.com/supatype/server/issues/266)) ([94e959e](https://github.com/supatype/server/commit/94e959e3dbc1697ce1e30aa67ff747e5a9340549))

## [2.33.0](https://github.com/supatype/server/compare/v2.32.2...v2.33.0) (2026-12-28)


### Features

* **schedules:** work declared queue handlers beside timed jobs ([#249](https://github.com/supatype/server/issues/249)) ([eaa6007](https://github.com/supatype/server/commit/eaa60077b9b095212d303bf75c6ae4e9cea4c183))

## [2.32.2](https://github.com/supatype/server/compare/v2.32.1...v2.32.2) (2026-12-28)


### Bug Fixes

* **auth:** keep idle database connections when no idle limit is set ([#258](https://github.com/supatype/server/issues/258)) ([eb5a10a](https://github.com/supatype/server/commit/eb5a10a5688e1d7997997767a9960d94f75a3cbf))
* **gateway:** narrow the public object exemption to reads of one object ([#262](https://github.com/supatype/server/issues/262)) ([7d7ff23](https://github.com/supatype/server/commit/7d7ff2353209f160370b122fdef99dabeb31d583))
* **server:** keep the heap inside the container's memory limit ([#261](https://github.com/supatype/server/issues/261)) ([ca1ec4b](https://github.com/supatype/server/commit/ca1ec4be006435b7ab0c859564a8a1d72f5c8350))

## [2.32.1](https://github.com/supatype/server/compare/v2.32.0...v2.32.1) (2026-12-28)


### Bug Fixes

* **gateway:** let a signed URL be read without an API key ([#257](https://github.com/supatype/server/issues/257)) ([acc1a0e](https://github.com/supatype/server/commit/acc1a0e3f280ff61d169915152fcab3813e939aa))
* **proxy:** open the tunnel only after the backend accepts the upgrade ([#260](https://github.com/supatype/server/issues/260)) ([4a4e183](https://github.com/supatype/server/commit/4a4e1838c8585b442a3d1447c715f4163172c7a4))

## [2.32.0](https://github.com/supatype/server/compare/v2.31.1...v2.32.0) (2026-12-27)


### Features

* **gateway:** apply per-function CORS from the route manifest ([#251](https://github.com/supatype/server/issues/251)) ([2695f34](https://github.com/supatype/server/commit/2695f34bb473f4794f1f5ce5dec8333997c6b8be))


### Bug Fixes

* **changelog:** replace a replication slot Postgres has invalidated ([#250](https://github.com/supatype/server/issues/250)) ([b9b1b76](https://github.com/supatype/server/commit/b9b1b768ee464dcde141a1a2af19dbd462c8acad))

## [2.31.1](https://github.com/supatype/server/compare/v2.31.0...v2.31.1) (2026-12-27)


### Bug Fixes

* **static:** control who may frame a hosted site ([#254](https://github.com/supatype/server/issues/254)) ([c5831a4](https://github.com/supatype/server/commit/c5831a41d4148f5f912d2e2d1f2783adb3044959))

## [2.31.0](https://github.com/supatype/server/compare/v2.30.0...v2.31.0) (2026-12-27)


### Features

* **mcp:** add create_project and allow_origins to the platform MCP ([#252](https://github.com/supatype/server/issues/252)) ([9155ad3](https://github.com/supatype/server/commit/9155ad3cf84c88733d1202cff15703d368da2aaf))

## [2.30.0](https://github.com/supatype/server/compare/v2.29.0...v2.30.0) (2026-12-26)


### Features

* **appmcp:** describe rich text and blocks fields so an agent writes the shape the CHECK accepts ([#244](https://github.com/supatype/server/issues/244)) ([67d6a06](https://github.com/supatype/server/commit/67d6a06aa54f2af9189da56cd93d65c26bba9935))


### Bug Fixes

* **mcp:** finish subscriptions/listen and stream SSE responses ([#247](https://github.com/supatype/server/issues/247)) ([3d98534](https://github.com/supatype/server/commit/3d98534d65ec4da2f304a5e77dbc2893c46ac898))

## [2.29.0](https://github.com/supatype/server/compare/v2.28.0...v2.29.0) (2026-12-24)


### Features

* **admin:** report the Kafka address beside the database connection ([#245](https://github.com/supatype/server/issues/245)) ([2bc3020](https://github.com/supatype/server/commit/2bc302086062a7fc2ec9ce79e7ad58d7faf1c7a8))

## [2.28.0](https://github.com/supatype/server/compare/v2.27.0...v2.28.0) (2026-12-20)


### Features

* **auth:** add passkey sign-in endpoints ([78ff43b](https://github.com/supatype/server/commit/78ff43b11334623552d278f5c8b58da023302ec4))
* **auth:** add passkey sign-in endpoints ([43f7969](https://github.com/supatype/server/commit/43f7969231ed19462df3af22bf0fa6c7c1f23443))

## [2.27.0](https://github.com/supatype/server/compare/v2.26.0...v2.27.0) (2026-12-19)


### Features

* **rowcache:** register on manifest install, and invalidate the response cache on any write ([#239](https://github.com/supatype/server/issues/239)) ([678fc33](https://github.com/supatype/server/commit/678fc3355616fe06e810a07ad11100d102efb3b2))


### Bug Fixes

* **gateway:** enforce GraphQL introspection, max depth and max rows ([#236](https://github.com/supatype/server/issues/236)) ([11d75a7](https://github.com/supatype/server/commit/11d75a74ce9ac431d52d07214a7dd8a1d8f440c2))

## [2.26.0](https://github.com/supatype/server/compare/v2.25.0...v2.26.0) (2026-12-19)


### Features

* store job runs and send schema-declared webhooks ([ff43aa5](https://github.com/supatype/server/commit/ff43aa5483205163cd97c53b44f2289059ad91b7))
* store job runs and send schema-declared webhooks ([43486ed](https://github.com/supatype/server/commit/43486edec8cf66168ce396c4fb3fd35e59d84298))

## [2.25.0](https://github.com/supatype/server/compare/v2.24.1...v2.25.0) (2026-12-17)


### Features

* **integrations:** add connection reset API ([904c48b](https://github.com/supatype/server/commit/904c48bb961b56f990447f31ea46d599527e8f99))
* **integrations:** add connection reset API ([e3e29ba](https://github.com/supatype/server/commit/e3e29ba9856cc08bb9f6b7b9d71ad072cc22315e))

## [2.24.1](https://github.com/supatype/server/compare/v2.24.0...v2.24.1) (2026-12-17)


### Bug Fixes

* **integrations:** reconcile missing first-copy sync rows for existing connections ([6d1a608](https://github.com/supatype/server/commit/6d1a6084bcd843a89e96c673c20a0954c953a443))
* **integrations:** trigger release for sync source reconciliation ([9892ff4](https://github.com/supatype/server/commit/9892ff44e56208ef0c3e5676fe7e0cc17205ff7c))

## [2.24.0](https://github.com/supatype/server/compare/v2.23.3...v2.24.0) (2026-12-17)


### Features

* **integrations:** support fixed sign-in claims and single-object first copies ([f418906](https://github.com/supatype/server/commit/f41890692c765f4986fe44e46988344dc4bad751))

## [2.23.3](https://github.com/supatype/server/compare/v2.23.2...v2.23.3) (2026-12-16)


### Bug Fixes

* **oauth:** accept CIMD clients that support public auth ([#227](https://github.com/supatype/server/issues/227)) ([682c8c1](https://github.com/supatype/server/commit/682c8c1c48f857d9e89de5ecbc503ec4f794c060))
* **oauth:** accept loopback redirects on any port ([#225](https://github.com/supatype/server/issues/225)) ([9213fd3](https://github.com/supatype/server/commit/9213fd37d02bf54bf76e414097f5c9580b0c304a))

## [2.23.2](https://github.com/supatype/server/compare/v2.23.1...v2.23.2) (2026-12-15)


### Bug Fixes

* **mcp:** give every platform tool parameter a JSON schema type ([#223](https://github.com/supatype/server/issues/223)) ([531ec71](https://github.com/supatype/server/commit/531ec71f5f2555d4dbc8c630cf05e5ede2a31ad2))

## [2.23.1](https://github.com/supatype/server/compare/v2.23.0...v2.23.1) (2026-12-15)


### Bug Fixes

* **mcp:** advertise the deploy scope and mark every platform tool explicitly ([#221](https://github.com/supatype/server/issues/221)) ([f8bfc8e](https://github.com/supatype/server/commit/f8bfc8e70824b14643cef2fe562510608dd5a1c6))

## [2.23.0](https://github.com/supatype/server/compare/v2.22.0...v2.23.0) (2026-12-15)


### Features

* **mcp:** add site source build tools and supatype rebuild target ([#218](https://github.com/supatype/server/issues/218)) ([1e15272](https://github.com/supatype/server/commit/1e15272840d867d333c91c489e970ea7c231dbbe))
* **server:** apply effective app MCP settings and add platform MCP settings tools ([#219](https://github.com/supatype/server/issues/219)) ([ac70f07](https://github.com/supatype/server/commit/ac70f079be44e078f0446303ab094db58956fc40))

## [2.22.0](https://github.com/supatype/server/compare/v2.21.0...v2.22.0) (2026-12-15)


### Features

* **mcp:** add list_deploy_plans and give plan-building calls 55s ([#209](https://github.com/supatype/server/issues/209)) ([f5ea1e6](https://github.com/supatype/server/commit/f5ea1e6b98baef995cd9054b3b3099fab0b33036))
* **mcp:** follow a tenant's key version when its gateway refuses the proof ([#210](https://github.com/supatype/server/issues/210)) ([dff6355](https://github.com/supatype/server/commit/dff6355ea8c3f7d1fd47dd70970d2f58a1bda10b))
* **platformmcp:** preview billing notice in the MCP surfaces ([#213](https://github.com/supatype/server/issues/213)) ([a302277](https://github.com/supatype/server/commit/a302277576723fb14fbb3c98f5333b007eed0a25))
* **platformmcp:** say the preview is billed by the hour and that the schema copy runs after provisioning ([#212](https://github.com/supatype/server/issues/212)) ([ea273b6](https://github.com/supatype/server/commit/ea273b66ccff7fe3bf48276a2aa67e8d16db1a37))
* **server:** static site content rebuilds ([#211](https://github.com/supatype/server/issues/211)) ([7a8393c](https://github.com/supatype/server/commit/7a8393c11b9d9b2b2284add56c956e6d1baca14d))

## [2.21.0](https://github.com/supatype/server/compare/v2.20.1...v2.21.0) (2026-12-14)


### Features

* **integrations:** let a list or refetch shape place a source's child rows ([#214](https://github.com/supatype/server/issues/214)) ([4aea6f7](https://github.com/supatype/server/commit/4aea6f73a860e14de4871d08aedace15b707ba38))
* **integrations:** run a declared key swap from the renewal pass ([#215](https://github.com/supatype/server/issues/215)) ([9a5825f](https://github.com/supatype/server/commit/9a5825fd009f8a43ea24c82f057d4bda2e6bbb07))

## [2.20.1](https://github.com/supatype/server/compare/v2.20.0...v2.20.1) (2026-12-14)


### Bug Fixes

* **integrations:** connection keys follow database encryption changes without a restart ([#206](https://github.com/supatype/server/issues/206)) ([c533f36](https://github.com/supatype/server/commit/c533f36164ccaed1066c62e01586f45b02242d2a))
* **integrations:** fill placeholders in GraphQL variables ([#208](https://github.com/supatype/server/issues/208)) ([4395230](https://github.com/supatype/server/commit/43952309f30e2afd9eafd9a72f6e64f7929fea33))
* **log:** keep credentials in query strings out of the request logs ([#205](https://github.com/supatype/server/issues/205)) ([f1e4573](https://github.com/supatype/server/commit/f1e4573aea785167c9e406d59083f79c039d0702))

## [2.20.0](https://github.com/supatype/server/compare/v2.19.0...v2.20.0) (2026-12-13)


### Features

* **integrations:** keep session values on a connection, stamp them on rows, hand out keys by them ([#203](https://github.com/supatype/server/issues/203)) ([d669dfb](https://github.com/supatype/server/commit/d669dfbbf428856f77791047d010b9ac278ab4e4))

## [2.19.0](https://github.com/supatype/server/compare/v2.18.0...v2.19.0) (2026-12-13)


### Features

* **auth:** sign in users with a token from a trusted outside issuer ([#196](https://github.com/supatype/server/issues/196)) ([2464ad3](https://github.com/supatype/server/commit/2464ad3ecce004c928a10f8c5f1e4176b47ffb87))
* **integrations:** generic integrations, sync, erasure and timed jobs ([#201](https://github.com/supatype/server/issues/201)) ([b8a9b2e](https://github.com/supatype/server/commit/b8a9b2e9260bedfe6774c27e4042d79696d42ac8))


### Bug Fixes

* **auth:** read grant_type from the query string only ([#197](https://github.com/supatype/server/issues/197)) ([69799db](https://github.com/supatype/server/commit/69799dbc23f11e7470a60b9e52622cd0834e0b97))

## [2.18.0](https://github.com/supatype/server/compare/v2.17.0...v2.18.0) (2026-12-13)


### Features

* **hooks:** keep after-hook deliveries that ran out of retries as dead letters ([#195](https://github.com/supatype/server/issues/195)) ([6decba9](https://github.com/supatype/server/commit/6decba987e255f22503adf605bd475e061e18151))
* **mcp:** allow_destructive and rollback_schema ([#199](https://github.com/supatype/server/issues/199)) ([6502a6c](https://github.com/supatype/server/commit/6502a6c923863d0691bb8fdfb97e22a626764a9d))
* **mcp:** rollback_functions and list_function_versions ([#198](https://github.com/supatype/server/issues/198)) ([83c7cdf](https://github.com/supatype/server/commit/83c7cdf33afe5e4554c2d5c2e4150eea14e3dd73))
* **mcp:** stage_site_files, publish_site and rollback_site ([#200](https://github.com/supatype/server/issues/200)) ([56a0354](https://github.com/supatype/server/commit/56a0354d28b54769c57a4b38dd70ea7112cea8cd))
* nested write route for a record and its child rows ([#194](https://github.com/supatype/server/issues/194)) ([ab30cc0](https://github.com/supatype/server/commit/ab30cc064608d11e3a00738eb60cb06f34d469ea))


### Bug Fixes

* **deno:** make Stop wait for the restart loop to return ([#193](https://github.com/supatype/server/issues/193)) ([34fc1f9](https://github.com/supatype/server/commit/34fc1f93bc8a4262bd97c078c4fb463776af4265))
* **deps:** Go 1.26.12, x/net 0.64.0 and go-oidc 3.22.0 for reachable vulnerabilities ([#191](https://github.com/supatype/server/issues/191)) ([320ec8f](https://github.com/supatype/server/commit/320ec8ffaadea015a09b934cee2262788ecb2a7c))

## [2.17.0](https://github.com/supatype/server/compare/v2.16.0...v2.17.0) (2026-12-10)


### Features

* drafts on models with a composite key ([#185](https://github.com/supatype/server/issues/185)) ([a36baea](https://github.com/supatype/server/commit/a36baeaa83709da87fc076c3cf8e78cf7a715ca1))
* **gateway:** admit an elevated MCP relay with no linked project user, and bind relayed tokens to their mode ([#189](https://github.com/supatype/server/issues/189)) ([227a6cc](https://github.com/supatype/server/commit/227a6cc559b7e20e2e9c79a0b28a34c10b200270))
* **modelhooks:** treat supatype.increment as a managed call ([#177](https://github.com/supatype/server/issues/177)) ([8b496e0](https://github.com/supatype/server/commit/8b496e0cd087139c7e44ff72b6f8168efe758ac2))
* **studioauth:** let the control plane use preview links as the project ([#188](https://github.com/supatype/server/issues/188)) ([9e354a5](https://github.com/supatype/server/commit/9e354a5405fa8cfd47b930b241cfe29bf718e316))


### Bug Fixes

* address a record by every key field on a model with a composite key ([#184](https://github.com/supatype/server/issues/184)) ([0bbe2ef](https://github.com/supatype/server/commit/0bbe2ef1bc141a129a7711d8b9a569f138093578))
* **auth:** delete a user's Studio membership through the engine's function ([#186](https://github.com/supatype/server/issues/186)) ([1406d99](https://github.com/supatype/server/commit/1406d9915f86720d2d3565cc805e9b635d7a63e6))

## [2.16.0](https://github.com/supatype/server/compare/v2.15.0...v2.16.0) (2026-12-09)


### Features

* **gateway:** admit a control plane relayed call on the MCP routes ([#179](https://github.com/supatype/server/issues/179)) ([6261e0d](https://github.com/supatype/server/commit/6261e0d9cabc7034f44c312f4d298781eb258d47))
* **mcp:** platform MCP data tools over the control plane relay ([#180](https://github.com/supatype/server/issues/180)) ([bd825e7](https://github.com/supatype/server/commit/bd825e7d85c090bded9ee7d5922dac6ca4b90f23))
* **mcpproof:** proof v2 covers the body, with a nonce and replay refusal ([#183](https://github.com/supatype/server/issues/183)) ([78459b3](https://github.com/supatype/server/commit/78459b3183fdc637833d5e8a435c9898d64402b9))
* **mcp:** register the data tools with a caller resolved per call ([#178](https://github.com/supatype/server/issues/178)) ([63a29e1](https://github.com/supatype/server/commit/63a29e12d57358fbab7e06c6cb85da77df41ddb1))

## [2.15.0](https://github.com/supatype/server/compare/v2.14.0...v2.15.0) (2026-12-08)


### Features

* **mcp:** platform MCP with account tools for mcp.supatype.com ([#175](https://github.com/supatype/server/issues/175)) ([2e0ded3](https://github.com/supatype/server/commit/2e0ded307f4dfc2f81315871d80c9e0af1edeb69))

## [2.14.0](https://github.com/supatype/server/compare/v2.13.0...v2.14.0) (2026-12-08)


### Features

* **gateway:** answer a read-only database with the plan limit refusal on Cloud ([44f7082](https://github.com/supatype/server/commit/44f70824a99f1dfc896405669b30f5be59c0533c))
* **platform:** refuse new sign-ins while the org is held at its MAU allowance ([#169](https://github.com/supatype/server/issues/169)) ([9808f9f](https://github.com/supatype/server/commit/9808f9f752bb30eb2d48fed19b929444fc63d955))

## [2.13.0](https://github.com/supatype/server/compare/v2.12.0...v2.13.0) (2026-12-06)


### Features

* **auth:** RFC 8414 discovery in managed mode and iss on authorization responses ([#170](https://github.com/supatype/server/issues/170)) ([3c39666](https://github.com/supatype/server/commit/3c3966677d66b9dc3fa72ae88d02aecf520aa1ed))
* **mcp:** give every project and app MCP tool a title ([#164](https://github.com/supatype/server/issues/164)) ([3777bac](https://github.com/supatype/server/commit/3777bacd9e640993f03f6baeb0b2fc30a0b41916))
* **oauth:** per-resource scope policy, consent-set scope, and resource guards ([#171](https://github.com/supatype/server/issues/171)) ([85dcf63](https://github.com/supatype/server/commit/85dcf638d9aff70b9d1ad0b10d834dfbf86bafc3))


### Bug Fixes

* **mcp:** tell clients which scopes to ask the Studio MCP for ([#173](https://github.com/supatype/server/issues/173)) ([1f6bd0a](https://github.com/supatype/server/commit/1f6bd0af6ef6322a9f7b034699cef6dc17f50c0a))
* **platform:** log at warn when the control plane refuses a gateway's calls ([#168](https://github.com/supatype/server/issues/168)) ([64216c9](https://github.com/supatype/server/commit/64216c97f825254541d49ecdecfe1d0d04b02b22))

## [2.12.0](https://github.com/supatype/server/compare/v2.11.0...v2.12.0) (2026-12-05)


### Features

* **app-mcp:** nested writes, and drafts models written as drafts ([#161](https://github.com/supatype/server/issues/161)) ([74bb92b](https://github.com/supatype/server/commit/74bb92bd588fd09a6b562a1ea7f965be9f3d6bb5))

## [2.11.0](https://github.com/supatype/server/compare/v2.10.0...v2.11.0) (2026-12-04)


### Features

* **functions:** per-tenant call deadlines and JSON errors from the functions proxy ([#159](https://github.com/supatype/server/issues/159)) ([06d803b](https://github.com/supatype/server/commit/06d803bcc082a443abf0a2d1acd1bf1e8099a130))


### Bug Fixes

* **hooks:** answer ctx.previous() on the path the gateway routes to it ([#162](https://github.com/supatype/server/issues/162)) ([f7a9bd2](https://github.com/supatype/server/commit/f7a9bd25ca64115054969420c2fe3d93c0e683c8))

## [2.10.0](https://github.com/supatype/server/compare/v2.9.0...v2.10.0) (2026-12-02)


### Features

* **app-mcp:** phase 3: custom tools, SQL tools, bulk upsert, confirmation by input request ([#156](https://github.com/supatype/server/issues/156)) ([31a3404](https://github.com/supatype/server/commit/31a3404fc42d0a86c4e374e5a199770904d1979c))

## [2.9.0](https://github.com/supatype/server/compare/v2.8.1...v2.9.0) (2026-12-01)


### Features

* **app-mcp:** phase 2: read hints, output cap, keyset cursor, per-project limits, runtime switch, CIMD ([#152](https://github.com/supatype/server/issues/152)) ([a38cc24](https://github.com/supatype/server/commit/a38cc24af6312829ac143eb0c90569cbba35b7a4))

## [2.8.1](https://github.com/supatype/server/compare/v2.8.0...v2.8.1) (2026-11-30)


### Bug Fixes

* **mcp,auth:** advertise the app MCP scopes, name the app in its metadata, and say when an address is refused ([29bcbbf](https://github.com/supatype/server/commit/29bcbbfb717ea68746b311349c228596c3bd7dd6))
* **mcp,auth:** app MCP scopes in discovery, app name in metadata, 422 for refused recipients ([be74ef8](https://github.com/supatype/server/commit/be74ef876bff49587962b5e588af713a0decf282))

## [2.8.0](https://github.com/supatype/server/compare/v2.7.0...v2.8.0) (2026-11-30)


### Features

* app MCP for an app's own users (phase 1) ([8126849](https://github.com/supatype/server/commit/8126849b340e32ae4b7e20f4eb4eddd2dba5f507))
* **auth:** per-user API keys for the app MCP ([3450055](https://github.com/supatype/server/commit/34500550479ee7313958184e662e347277551388))
* **gateway:** answer the default consent page's config, and embed the built page ([afedb05](https://github.com/supatype/server/commit/afedb0531f0cca46884df9ee202034c649a93505))
* **gateway:** let the app MCP call rpc/publish for exposed versioned models ([90a781c](https://github.com/supatype/server/commit/90a781c3f078172824f4f171f8ad5775423011cb))
* **gateway:** serve the app MCP's routes and enforce its exposure ([ccfabb2](https://github.com/supatype/server/commit/ccfabb29900bf8a1ee267654550e10f6b692c412))
* **mcp:** learn a project's custom-domain hosts from its gateway ([05324ad](https://github.com/supatype/server/commit/05324ad1ba9a418bdde2c45bd09294ce11a425d7))
* **mcp:** split the issuer from the request origin and keep the Studio MCP on the platform host ([bf17ab7](https://github.com/supatype/server/commit/bf17ab72a45437c82cd6e7ac206e3566cf450cf3))
* **oauth:** let the consent page render the project's captcha, with a CSP that allows only that provider ([8b44787](https://github.com/supatype/server/commit/8b447878bc18416793f38645d5e369697bedb874))
* **oauth:** per-resource approval pages, mcp scopes and a dynamic registration switch ([d8c1ae1](https://github.com/supatype/server/commit/d8c1ae1172a51acba4bf61efd304c8c9e05a8160))
* **oauth:** serve a default consent page bundle at /oauth/consent ([c3cb234](https://github.com/supatype/server/commit/c3cb234cc4170354d338daec258c8cfb5c42f2cd))
* **proxy:** read the app MCP exposure from the route manifest ([0ec0fff](https://github.com/supatype/server/commit/0ec0fffbd5b80affedb4813904f210e52e39a3f6))


### Bug Fixes

* **appmcp:** key the exchange cache by resource and remember refused keys for 30s ([e4c97e7](https://github.com/supatype/server/commit/e4c97e7c6e558466dc031d5d2c1321aa2f617f4e))
* **appmcp:** read Project.Issuer as a field now that domains made it a string ([165abfc](https://github.com/supatype/server/commit/165abfc9dc332992d7c5db22d77b9fe70d79beef))
* **auth:** accept the configured authorization pages as return addresses, and keep consent page images to its own origin ([84b1900](https://github.com/supatype/server/commit/84b1900ccfe6d95348659cace82bdc551ee28cd9))
* **auth:** end MCP API keys with the sign-in they came from, and bound making them ([ffc7528](https://github.com/supatype/server/commit/ffc7528aa554919ae67f453ecc20757caca686d4))
* **gateway,appmcp:** limit key exchanges per client address ([0076912](https://github.com/supatype/server/commit/0076912d9c2eccfc02f411e35dad6373901582a9))
* **gateway:** accept an app MCP audience only on the project's own origins ([33c8f66](https://github.com/supatype/server/commit/33c8f666e232faa622217e12056098d51231118a))
* **gateway:** drop forged MCP markers, run app calls only as authenticated and refuse when sessions cannot be checked ([c8df6b2](https://github.com/supatype/server/commit/c8df6b2e3b412f5009de006a20d2e3492c9e1a86))
* **gateway:** parse app MCP select, order and filters the strict way and pin writes to one record ([199528d](https://github.com/supatype/server/commit/199528dde5aa3b2d8eb0f90498cb66523b610a63))
* **keyspace:** carry the app MCP entry from a managed tenant's config into the manifest ([36a3848](https://github.com/supatype/server/commit/36a3848c711c8b608dd3d9c696b571555f12c4da))
* **mcp:** take the app resource's origin only from the project's own hosts ([0c0cda0](https://github.com/supatype/server/commit/0c0cda091a7d21a3f3790e2e3992a5ffa32b11c1))
* **modelhooks:** judge schedule_publish and create_record(s) as a publish and an insert ([423bb7f](https://github.com/supatype/server/commit/423bb7f998db81921c1ea0dad40ee12550d90c31))
* **modelhooks:** refuse a save_drafts that publishes a model with before hooks or validators ([ff4e94a](https://github.com/supatype/server/commit/ff4e94ab18bd90e7c9b2cb0909b82729f7eb0d43))
* **modelhooks:** run a model's before-change hook and validators when a draft is published ([d1147ef](https://github.com/supatype/server/commit/d1147ef8f4c6580143d7eb825bf112366b886f9e))
* **modelhooks:** run a model's before-change hook when content is unpublished ([d1e0c9a](https://github.com/supatype/server/commit/d1e0c9a77608ebea61e64d7201cf3c4c56f724ed))
* **modelhooks:** tell a hook when a write came through the app MCP ([320aed3](https://github.com/supatype/server/commit/320aed3b0872532781975f301b61090e5bda9424))
* **oauth:** issue app MCP resources only for the project's own hosts and normalise the DCR switch ([2e2fa49](https://github.com/supatype/server/commit/2e2fa4998ca1a199faf81a16509e10bd754ec489))

## [2.7.0](https://github.com/supatype/server/compare/v2.6.1...v2.7.0) (2026-11-29)


### Features

* **mcp:** project MCP service, token confinement and session-ended access ([#145](https://github.com/supatype/server/issues/145)) ([d91a517](https://github.com/supatype/server/commit/d91a51709c21e5feaa16f9e18dd08e2b6766f296))

## [2.6.1](https://github.com/supatype/server/compare/v2.6.0...v2.6.1) (2026-11-26)


### Bug Fixes

* **auth:** floor the anonymous sign-in limiter at one request ([0c0b3ae](https://github.com/supatype/server/commit/0c0b3ae8c1f339f57dbe3e1f492869e258232d61))

## [2.6.0](https://github.com/supatype/server/compare/v2.5.0...v2.6.0) (2026-11-26)


### Features

* **admin:** include the static app's Cache-Control in the site status ([f8cc170](https://github.com/supatype/server/commit/f8cc170ca2fd5c805dcdca6e54037a6e0343c26d))
* **admin:** report what the app mount serves at /admin/v1/site/status ([fbdb8aa](https://github.com/supatype/server/commit/fbdb8aa7c95fe7537184d02fcbd2cca1845556fc))
* **admin:** say in the site status whether the config set the SPA fallback ([176c052](https://github.com/supatype/server/commit/176c052077aa81f80665caa9ab1b0d8751985b24))
* **afterhooks:** let the change-log listener read on its own DSN ([dcbc0f0](https://github.com/supatype/server/commit/dcbc0f05f15ccbec50341a5bb9b437b1e1235cc6))
* **auth:** publish the captcha provider and site key on the settings endpoint ([03ce9fb](https://github.com/supatype/server/commit/03ce9fb537e4cf189b5743c855e6f467733d8d86))
* **conf:** default JWT.Aud to authenticated when SUPATYPE_JWT_AUD is unset ([cc1c925](https://github.com/supatype/server/commit/cc1c925889c54f77035bde481208aa95017175dd))
* **deno:** opt-in echo of function worker output to the server's own stdout ([5cbfb2e](https://github.com/supatype/server/commit/5cbfb2e8cb1477195c383f25bdc4783f9a72966b))
* **gateway:** verify tenant signatures with per-tenant keys ([15a1f00](https://github.com/supatype/server/commit/15a1f00ac7ee5df5294915492ea75bcc4fff334b))
* **keyspace:** scoped key layout for per-tenant keyspace logins ([7f99234](https://github.com/supatype/server/commit/7f99234ba58b259e628d0e2b253ff695b29c034c))
* **mailer:** SES with a project's own key and region ([6468897](https://github.com/supatype/server/commit/646889753ca3e39a890b8b969f07c3e75c0948c4))
* **managed:** an internal entrance for a project's own functions and hooks ([febcfba](https://github.com/supatype/server/commit/febcfba19072675f08070ba8c44856b0ed026a2c))
* **managed:** carry the live site pointer in the tenant config and route manifest ([d0dd9a6](https://github.com/supatype/server/commit/d0dd9a60ed05d1f8c373640a77aba56b41b0624f))
* **managed:** serve a project's static site on its own app listener ([5fa54b4](https://github.com/supatype/server/commit/5fa54b401955c8d4ed834e1022b996108e94ea4b))
* **managed:** switch storage and GraphQL per tenant, and say why GraphQL is off ([dd16796](https://github.com/supatype/server/commit/dd167962ba0389efe0a804cd457810257e061db5))
* **manifest:** carry a site's public values in the route manifest and tenant config ([62b1e98](https://github.com/supatype/server/commit/62b1e98f5f0b77ca2425b01558de1106f3936e54))
* **publicenv:** serve the site's public values beside the address and anon key ([5f220ee](https://github.com/supatype/server/commit/5f220eee798f07857b0973b67e8d5a8ee8f79ff9))
* **site:** budget from the site pointer, keep only the live version ([94587eb](https://github.com/supatype/server/commit/94587ebe2b88e029fbd7782a607063d3dfdf8bfc))
* **site:** sync a project's live site to local disk and serve it ([cfa17f7](https://github.com/supatype/server/commit/cfa17f73e4c58786fa689f53d39f5b28d9520859))
* **static:** serve about.html at /about ([324305b](https://github.com/supatype/server/commit/324305b928b54d75fcca4c5910096c1335a18661))
* **studio:** report SITE_URL on the admin-only studio config route ([519e547](https://github.com/supatype/server/commit/519e5475d5cc7ca5c070aa1ae662bcd5214d31f3))


### Bug Fixes

* **admin:** answer 503 when the keyspace statistics views are absent ([e545863](https://github.com/supatype/server/commit/e545863b591f29a432ea3d1cd3dccb4bd3a401c2))
* **audit:** record the request's address when a call site passes none ([f087b27](https://github.com/supatype/server/commit/f087b270ba47c7f7af26d225ef3f9f3845d515c9))
* **auth:** apply the per-environment email cap when confirmations are off ([de6de68](https://github.com/supatype/server/commit/de6de689d16f8a568df77b9a04034c2656c6b6b2))
* **auth:** believe a forwarded client address only with the forwarding secret ([665b6b8](https://github.com/supatype/server/commit/665b6b886596083a7c15dad17b4c4ce19c0115a5))
* **auth:** make SAML assertion and OAuth client registration limits hold their configured number ([f40fdab](https://github.com/supatype/server/commit/f40fdabe0f509f46e493bd3b967c1e49e28dc379))
* **auth:** make token refresh, SSO, MFA and Web3 limits refuse a burst over the limit ([482c894](https://github.com/supatype/server/commit/482c8942c64e8bee808a6728f50961076d26f5d1))
* **auth:** make verify and OTP limits refuse a burst over the limit, per client address ([13e59e1](https://github.com/supatype/server/commit/13e59e11929c9acf8f6124d2910f98de2d218e09))
* **auth:** say plainly what to do when a provider reports the account email as not verified ([f2f4cb0](https://github.com/supatype/server/commit/f2f4cb03079f3f0953093d4a88e3c4949fa876f9))
* **captcha:** answer 400 captcha_failed when the request has no captcha token ([24a7879](https://github.com/supatype/server/commit/24a787978629fa771dd6679502f8ab929940d416))
* **cmd:** read --config-dir into the environment before startup config validation ([78f721d](https://github.com/supatype/server/commit/78f721d16445835d6ffbea5dbc704d46ceb83444))
* **conf:** the server's -c file overrides the environment again; only tests keep it ([0683daf](https://github.com/supatype/server/commit/0683daff753a8def1ac2f8ff4b8f11c051422bf4))
* **deno:** start the functions worker from an environment allowlist ([17bed53](https://github.com/supatype/server/commit/17bed5332231818803b35e8b8fdcf70dc1b9e7de))
* **deno:** stop remapping SUPATYPE_EDGE_ variables into the functions worker ([84ff4f4](https://github.com/supatype/server/commit/84ff4f48d21d971b91558ba8be0a05924bcc6011))
* **deps:** raise OpenTelemetry to v1.47.0 for GO-2026-6974 and GO-2026-6975 ([9598717](https://github.com/supatype/server/commit/95987171c414f88bf26e2db12757aea46513abc6))
* **functions:** follow invocation routing in the admin list and refuse reserved and dot-segment paths ([e1086b6](https://github.com/supatype/server/commit/e1086b621711a242c0b3576566098fc96d64717a))
* **functions:** refuse a secret name that breaks the one naming rule when setting an env var ([b636b76](https://github.com/supatype/server/commit/b636b76772e33c8aa975364a0d3b84718800eca9))
* **functions:** tail logs from the worker the function runs on ([cda1510](https://github.com/supatype/server/commit/cda1510d9fc3a6cf5dee875fec642d7005f9302e))
* **gateway:** a studio config with no database configured is the file's answer ([a3d37d2](https://github.com/supatype/server/commit/a3d37d2a3f4dfdb18f95c8695aeff65ff713972b))
* **gateway:** answer 404 for a function name the tenant has not registered ([1bef477](https://github.com/supatype/server/commit/1bef47705842edaf4a22fe5dc57c91bb045e3b01))
* **gateway:** jitter the route subscription retry wait ([0c60a99](https://github.com/supatype/server/commit/0c60a9963e6689b11f46c098e1d8b4c6b0034058))
* **gateway:** re-read a project gateway's routes when the control plane changes them ([f08a6cb](https://github.com/supatype/server/commit/f08a6cb31d5cfa794ce76b591f8e5cde558ce3a0))
* **gateway:** reapply routes only when the keyspace manifest changed ([398fcff](https://github.com/supatype/server/commit/398fcff0d5213b9cdcc772dc6f58e2f62213d2e6))
* **gateway:** say GraphQL is switched off for the project when the CLI renders services.graphql: false ([9baaafe](https://github.com/supatype/server/commit/9baaafe3a136dd34bad1e6d466e84011ba656040))
* **gateway:** the storage-off message on a managed project points at the dashboard ([5051c20](https://github.com/supatype/server/commit/5051c205ae8d026d003d16771406d875e0aeeb84))
* **modes:** require a project API key on /graphql/v1 ([8d41853](https://github.com/supatype/server/commit/8d41853c8c05d2ece47a20432aec973eaf472a70))
* **observability:** add request metric labels through the otelhttp Labeler, WithMetricAttributesFn is deprecated in v0.70.0 ([23a4a86](https://github.com/supatype/server/commit/23a4a86971adb6a468e6ecbd00cab4784e1c496b))
* **realtime:** accept ?token= on /realtime/v1 ([ce8de5e](https://github.com/supatype/server/commit/ce8de5e40ccde069653f5c06e7fecdeb8a5c0ba2))
* **reloader,auth:** reload on a Kubernetes Secret update and report the settings version ([c30e44c](https://github.com/supatype/server/commit/c30e44cdacd8259e148e1999b1dd44886a07554d))
* **sqlrunner:** hand the editor's objects over through supatype_editor.hand_over() ([ba55457](https://github.com/supatype/server/commit/ba55457b311dd86011e92c10ef1db298b24e7c0e))
* **sqlrunner:** hand the editor's objects to the owner through the image's reassign function ([a77e675](https://github.com/supatype/server/commit/a77e675793cbe35493b21b6007614f95ab696173))
* **sqlrunner:** refuse a superuser target in the inline handover and correct the owner comment ([95b8845](https://github.com/supatype/server/commit/95b88455e974b15a648b1076f6db8a39b05fbde7))
* **static:** a miss under a service prefix is a JSON 404, never the app shell ([3af2d72](https://github.com/supatype/server/commit/3af2d72e9b69ae772c3b88bb381c8220439bb2c8))
* **studio-config:** serve the admin config a push stored in the database ([75a8b21](https://github.com/supatype/server/commit/75a8b210ffc96d10bfa00175d56b86df94c30dd3))
* **test:** a variable already in the environment beats hack/test.env, and the test database moves to 55440 ([0a9e63b](https://github.com/supatype/server/commit/0a9e63b0bebf205ffa5ddd26ab20f7717adbe88d))

## [2.5.0](https://github.com/supatype/server/compare/v2.4.0...v2.5.0) (2026-11-11)


### Features

* **gateway:** answer 503 when storage is switched off ([ac2a89d](https://github.com/supatype/server/commit/ac2a89ddd69c5019d9ffc3b23a0e59756fcb2495))


### Bug Fixes

* **auth:** close every other way in when SSO first links an account ([5b0fc85](https://github.com/supatype/server/commit/5b0fc8594f00b9c691dfe5579bef3ee1087fa76d))
* **deps:** bump Go to 1.26.11 for a reachable net/http vulnerability ([8a269c9](https://github.com/supatype/server/commit/8a269c91a312040ace5368bd4acee23e9aa9acda))
* **gateway:** call the dev app localhost, and end Deno with the server ([d27fc3f](https://github.com/supatype/server/commit/d27fc3f4bf1acafa9bff7d3cab13556f4f4e8b5c))
* SSO first-link takeover, storage 503 switch, dev proxy Host and Deno lifetime (0.9.2) ([3d568c6](https://github.com/supatype/server/commit/3d568c6e3fd013ec53157cb89141c741d1da6194))
* switch every service from one manifest map, log in to the keyspace, and answer 503 for an unreachable upstream ([e66a04c](https://github.com/supatype/server/commit/e66a04c7a8120db93fb4e68882489daf8da8c13c))

## [2.4.0](https://github.com/supatype/server/compare/v2.3.0...v2.4.0) (2026-11-08)


### Features

* **gateway:** serve the public API address and anon key at /supatype-env.json and /supatype-env.js ([8b31feb](https://github.com/supatype/server/commit/8b31febff7c0b0f0704430871ec127e6695a0c93))
* **saml:** a stable SP certificate, a two-key rotation, http metadata in dev, and name_id_format kept ([7d94855](https://github.com/supatype/server/commit/7d948555a9011e61348e9342100b0c446ed8c21c))
* **saml:** accept the next rotation key on the artifact binding too ([06ff17d](https://github.com/supatype/server/commit/06ff17df7a0e90834e1d5846a012f149a1a88887))
* **saml:** sign AuthnRequests with RSA-SHA256 ([0fb47d6](https://github.com/supatype/server/commit/0fb47d6409625dc8b668fc72e1eec067f839bae5))
* **sso:** verify provider domains by DNS, refuse emails outside them, and link on verified domains ([b4ed02e](https://github.com/supatype/server/commit/b4ed02e565680a45c3ac08081b0293e5f5f704e1))
* **studio:** only owners and admins may change SSO providers ([8f81d0d](https://github.com/supatype/server/commit/8f81d0d74823d6c09376e31607f2b0df8ebc8cda))


### Bug Fixes

* **auth:** answer a blank email or phone on signup with a validation error ([5664d08](https://github.com/supatype/server/commit/5664d08f4bb7b18e8ca58d7b7e2265a8aebb7be8))
* bring the SAML and public-env stack ([#105](https://github.com/supatype/server/issues/105) to [#117](https://github.com/supatype/server/issues/117)) into main ([f5849d4](https://github.com/supatype/server/commit/f5849d49bdc1a9d7f644d844537ec43b6313d5d9))
* **publicenv:** carry the misconfiguration reason in /supatype-env.js ([63ab9d9](https://github.com/supatype/server/commit/63ab9d92ca3b4fb519254867d4f1942b7bed7956))
* **publicenv:** name every missing setting in one 503 ([1eaf358](https://github.com/supatype/server/commit/1eaf358d7b28e9a3438b2e6637c49b7b1d56ee39))
* **sso:** answer 400 saml_metadata_fetch_failed when the server cannot fetch metadata_url ([76fce57](https://github.com/supatype/server/commit/76fce5778191ba46394ae58da1de8095844d254f))
* **sso:** let the SAML library refuse replayed assertions ([fb451f1](https://github.com/supatype/server/commit/fb451f1cb08a039f41418cfc3541ab5d39e74a2e))
* **sso:** let the SAML library refuse replayed assertions ([adf1f8c](https://github.com/supatype/server/commit/adf1f8c722407f761e02843c75482ce5c79b6bd6))
* **sso:** metadata fetch failures answer 400, and viewers read the SSO page ([216c5b1](https://github.com/supatype/server/commit/216c5b182f3464e81a0084f566272d12e4bcd2d9))
* **sso:** move SAML to github.com/supatype/saml and refuse replayed assertions ([c1a361a](https://github.com/supatype/server/commit/c1a361a59cd91672fe3b8c83015e91787a093e59))
* **sso:** move SAML to github.com/supatype/saml and refuse replayed assertions ([ba60ddb](https://github.com/supatype/server/commit/ba60ddbf9af29b97fc2994215f88a3701b7285f6))
* **static:** answer a directory without index.html with 404, and pin missing-asset 404s ([ccd3318](https://github.com/supatype/server/commit/ccd3318ca881e0e15cf94e6b1b7fccc791361f7f))
* **studio:** a viewer can read the SSO page ([2edeff6](https://github.com/supatype/server/commit/2edeff6be7095b293147a7e9f2a3bbf83b7bcccd))
* **studio:** a viewer's read of the SSO providers goes as the service role ([b5d04ee](https://github.com/supatype/server/commit/b5d04ee1e7fd404ff522a579f50d311c5a1b8aa8))

## [2.3.0](https://github.com/supatype/server/compare/v2.2.2...v2.3.0) (2026-11-04)


### Features

* **modelhooks:** deliver after hooks from the Postgres change log ([d0f843b](https://github.com/supatype/server/commit/d0f843bbd06723179600d17d61fea57d5c9a3cfd))
* **modelhooks:** deliver after hooks from the Postgres change log ([b77128c](https://github.com/supatype/server/commit/b77128c3b4480958eec107c91f4346bee4090147))


### Bug Fixes

* **auth:** refuse a signup with a password but no email or phone ([6679fff](https://github.com/supatype/server/commit/6679fff1edc2ce74ff29995efa648ccdcc01b6fb))
* blank-email signup, static 404s, and previous() scope ([7e29337](https://github.com/supatype/server/commit/7e2933760f02200a410a9a76f31961f3974b7f74))
* **changelog:** pass gosec and cover the listener to its floor ([a2ad377](https://github.com/supatype/server/commit/a2ad3773ebe4a5534b64fe41818f7618af7af901))
* **functions:** answer the admin list with no functions directory, rather than 404 ([8640b09](https://github.com/supatype/server/commit/8640b098a1827cf115ee0a9843330b5c63ef5f48))
* **functions:** answer the admin list with no functions directory, rather than 404 ([4789a79](https://github.com/supatype/server/commit/4789a790e91ecc9b159e016155807a60f9959e1b))
* **keyspace:** carry tables and validators in the managed tenant config ([ae8d118](https://github.com/supatype/server/commit/ae8d1185b4e78a41e3fe748e1a01c146fae3edf9))
* **modelhooks:** previous() returns only the rows the caller can change ([c28bda3](https://github.com/supatype/server/commit/c28bda3eb00ab88f10fb2d8ef1c02f0995468e1e))
* **static:** 404 a missing file instead of serving index.html ([ff57b46](https://github.com/supatype/server/commit/ff57b46795422c07a83c085fa93a3abf203d3231))

## [2.2.2](https://github.com/supatype/server/compare/v2.2.1...v2.2.2) (2026-11-02)


### Bug Fixes

* **gateway:** functions admin API at /admin/v1/functions (re-land [#95](https://github.com/supatype/server/issues/95)) ([9316be6](https://github.com/supatype/server/commit/9316be62d6ffded80199b1e0c260621ce90dfa48))

## [2.2.1](https://github.com/supatype/server/compare/v2.2.0...v2.2.1) (2026-11-02)


### Bug Fixes

* **auth:** put SAML endpoints under /auth/v1 when the external URL is the gateway root ([5db197d](https://github.com/supatype/server/commit/5db197da190a98c1365db1fcefb4a8d6ac572913))
* **auth:** set the auth search_path on every connection, and tighten the namespace ([90e7199](https://github.com/supatype/server/commit/90e71998948a7d640dc20087f7e83a5445381437))
* **auth:** third review round on the auth connection, namespace and logging ([91f44e2](https://github.com/supatype/server/commit/91f44e2745ed3a0970a99163d3ff05bc1dc5d65f))
* **config:** read a blank typed setting as unset so its default applies ([3a16c7b](https://github.com/supatype/server/commit/3a16c7bf93f647833c197bbfa7e4cfcf61a0e174))
* **config:** read blank typed settings as unset without touching the process environment ([6205255](https://github.com/supatype/server/commit/6205255af7935d42ab6c30630c8a8c23e7faa37a))
* **gateway:** send function calls to the port Deno was started on ([00a5dfd](https://github.com/supatype/server/commit/00a5dfd6e32cad0d061b2563d2f07e1d0d1c6b1f))
* keep legacy object lookups to their own name, and keep passwords out of URL errors ([397f0b0](https://github.com/supatype/server/commit/397f0b045d9bf51a2814dc717edc017c8bd486fa))
* **logging:** keep logging configured after a bad level, and apply LOG_FIELDS ([8c5d6c5](https://github.com/supatype/server/commit/8c5d6c565a0f503b42fd3b545aa388a9d02ef4d2))
* **mailer:** log the email body from the console mailer in dev mode ([24438e7](https://github.com/supatype/server/commit/24438e75a8704c85f68a3a48cbb461a82c494a65))
* **migrate:** stop setting the project database's search_path to auth ([2000556](https://github.com/supatype/server/commit/2000556b52000f0ed73faae21d77d61bf0cbdf5e))
* **objstore,auth:** bucket limits and access by mode, signed URL escaping, SAML paths, dev mail bodies ([0c0f8f6](https://github.com/supatype/server/commit/0c0f8f686d612eede1adb46b9cfb1a9b639f3b46))
* **objstore:** a custom bucket is never public ([a1130f5](https://github.com/supatype/server/commit/a1130f52d6b9e53edac0a8f4bfde20d46494fe09))
* **objstore:** correct a public custom bucket on its next update ([a6a10ab](https://github.com/supatype/server/commit/a6a10ab4b9954ca74528bec070856cc4aeb098c8))
* **objstore:** decode encoded object names, keep bucket access modes, stop at the size limit ([e8f7240](https://github.com/supatype/server/commit/e8f724090a2319916f3a01e31fcbc4b7a03fa6c5))
* **objstore:** enforce bucket size and type limits and keep the CLI's access mode ([18dbe01](https://github.com/supatype/server/commit/18dbe01b67a6ec8d7d92f384c0e7463e5fc293cf))
* **objstore:** escape the bucket and object name in native signed URLs ([95935a1](https://github.com/supatype/server/commit/95935a1d503a42eba0a113bb685060e0c49928bd))
* **objstore:** find old-layout names on every OS, but never across a dropped dot ([5438cb3](https://github.com/supatype/server/commit/5438cb3162c58d9a849849da56a7fcf55f212e3c))
* **objstore:** ignore the sidecar directory however it is cased when deleting a bucket ([86f47ae](https://github.com/supatype/server/commit/86f47ae9c52f942936dc6fe48ee1964c04c0e0bf))
* **objstore:** keep the sidecar tree out of reach of every object route ([984445b](https://github.com/supatype/server/commit/984445b0576d94e73dcd9b6d9996e576c08566ef))
* **objstore:** list a stored name only as a name that leads back to it ([0ea35d5](https://github.com/supatype/server/commit/0ea35d5e9e641f663b1dad32b32945f6ca22ea79))
* **objstore:** list prefixes refuse empty parts, access before the name, one refusal naming the name as sent ([0fe6bb4](https://github.com/supatype/server/commit/0fe6bb4f248565cf2a244714209eb168a7c4e9c7))
* **objstore:** never reach another object or the sidecars through an old or aliased name ([ae92689](https://github.com/supatype/server/commit/ae92689d193b2c8b957f2eb69e0effe99ef2cc5a))
* **objstore:** object routes serve registered buckets only, and no bucket can be the store's own directory ([44ad837](https://github.com/supatype/server/commit/44ad837802fe3a77c37842a0c484ac04a50ad362))
* **objstore:** read access by the bucket's access mode, answer an oversized chunked upload cleanly ([a7ae9b8](https://github.com/supatype/server/commit/a7ae9b8065460cea05ef01ea6e62c2a6b6e1f3ba))
* **objstore:** read every object name one way, check it where the route resolves; no test-only globals ([048bcf4](https://github.com/supatype/server/commit/048bcf4ec04b2659927711f368231dbef48b041c))
* **objstore:** refuse a bucket id the file system takes for an existing bucket ([6024ca8](https://github.com/supatype/server/commit/6024ca8af2c05cdeff1ed7d1408ffd7c3fa0fb9c))
* **objstore:** refuse an object name with a ".", ".." or empty part ([8453c2b](https://github.com/supatype/server/commit/8453c2b39cf57eb77f6637cd45ddef787e7b99d5))
* **objstore:** still reach objects Windows stored under the old layout ([cd8a95c](https://github.com/supatype/server/commit/cd8a95c6d9e4b060dfbec7cec79f6623d72fcb78))
* **objstore:** store every legal object name, whatever the OS allows in a file name ([b9f543a](https://github.com/supatype/server/commit/b9f543a85a7f6667284c541da8e7a024691f5884))
* **objstore:** strip one leading slash only, check a remove before deleting, sign only servable names ([d746358](https://github.com/supatype/server/commit/d74635834db59f9b77aaffd23d85c817271b1373))
* **objstore:** take naming rules from the storage file system and never reach an object by another name ([6e4e3da](https://github.com/supatype/server/commit/6e4e3dad707417beec70acd0960e94c7c08afe8a))
* pre-push tidy of the advisory lock release, the log tail, and gosec findings ([68b6788](https://github.com/supatype/server/commit/68b6788434cca829b707a305ac94ca2eb73280ad))
* **proxy:** bound the WebSocket upstream dial and stop it with the request ([81e365b](https://github.com/supatype/server/commit/81e365bd1eb5a66c60ac21e5da8e93e4d8185dbe))
* **proxy:** end both sides of a spliced WebSocket when one side hangs up ([cbcbdf3](https://github.com/supatype/server/commit/cbcbdf36bcd42eedccbed3de008440b761354acd))
* **proxy:** forward the bytes a client sends with its WebSocket upgrade ([5252a05](https://github.com/supatype/server/commit/5252a05bf1b62b144302bf8fb35076d8c339af69))
* **proxy:** offer only HTTP/1.1 when dialing a TLS WebSocket upstream ([33bfff7](https://github.com/supatype/server/commit/33bfff7f3c59fba2c78147fe85a082f3fe4ed264))
* **proxy:** reach an https or wss WebSocket target over TLS ([123c09d](https://github.com/supatype/server/commit/123c09da0c9381cf16cb5470c09208311ec8dccd))
* **proxy:** take over a wrapped connection for WebSocket upgrades and streams ([ca7fdda](https://github.com/supatype/server/commit/ca7fdda73f94d92d5117c8e3afcafd2075e951cb))

## [2.2.0](https://github.com/supatype/server/compare/v2.1.1...v2.2.0) (2026-10-26)


### Features

* **auth:** list and revoke sessions through the admin API ([55ef3ce](https://github.com/supatype/server/commit/55ef3ce17f6df9236dd64e6ffb91c9628d5f2ca8))
* **auth:** return a Studio sign-in to the server's own Studio address ([a5c9f79](https://github.com/supatype/server/commit/a5c9f79fe1000ab4a98fbf952ac4ff9cb2403edf))
* **gateway:** allow-listed admin endpoints for extensions, RLS and policies (SQ2) ([d461607](https://github.com/supatype/server/commit/d4616072cc9f3ec3ec0dcc618fd5dd9a78b22755))
* **gateway:** name supatype.create_record when an insert into a drafts model is refused ([e5e8360](https://github.com/supatype/server/commit/e5e8360035098a63b0c6cbaf3af43f32ee1ba937))
* **sqlrunner:** a read-only metadata catalogue for Studio's schema views (RQ3) ([4693bfa](https://github.com/supatype/server/commit/4693bfa9fbdc29f9d857f7affe0f194dba2ba1ae))
* **sqlrunner:** policies, ledgers and settings in the metadata catalogue (RQ3b) ([670ea9f](https://github.com/supatype/server/commit/670ea9f4953ec0aeb345199706a6be37dd1bc4aa))
* **sqlrunner:** read each migration's outcome and the newest push's status ([67f1806](https://github.com/supatype/server/commit/67f18067cd3ccb396a9461f38e4bd3652a428d20))
* **sqlrunner:** table introspection for every role that may read rows ([bcab52a](https://github.com/supatype/server/commit/bcab52a1270b519dfea898b183a09a64d4cde93e))
* **sqlrunner:** the SQL editor connects on its own non-superuser DSN (SEC-SQL) ([de91178](https://github.com/supatype/server/commit/de91178d82145b06d84136d6d0a9740640d52968))
* **studio:** a Studio-mode writer may create every field, masked ones included ([ff0b2e9](https://github.com/supatype/server/commit/ff0b2e92db1f96bee40153a4cda69a5511cbc2a8))
* **studioauth:** let editors read the storage schema's policies ([590957e](https://github.com/supatype/server/commit/590957efc119d96fc0e1001d3d3027738c18e61d))
* **studioauth:** offer a viewer no writes in the Studio session ([532b255](https://github.com/supatype/server/commit/532b2554bc4f3aaabd67e09867bf2337d91e83ae))
* **studioauth:** one shared role set, with a read-only viewer ([989863b](https://github.com/supatype/server/commit/989863b24e4f02052579445d6a1eb73c82ce4cae))
* **studioauth:** open the SQL editor to every role holding sqlEditor (RX1) ([9de5dfb](https://github.com/supatype/server/commit/9de5dfb4448df92333e4f4921df4d8b70b54f28a))
* **studioauth:** realtimeInspect capability and mediated forwarding for the inspector ([c659f4a](https://github.com/supatype/server/commit/c659f4a15a85c6fb021d214b23ede8a2f024ea29))
* **studioauth:** report the acting mode a request asks for (RX4) ([9347dd9](https://github.com/supatype/server/commit/9347dd9ec5b8e7eef34c227a233be9b1a285ccae))
* **studiomembers:** trust CLI and first-push seed membership changes ([03d2864](https://github.com/supatype/server/commit/03d2864700c0d8c80f8df4105e763c99212bc7f7))
* **studio:** Studio roles decide what Studio users may edit ([356fad2](https://github.com/supatype/server/commit/356fad21d09fc8b1296b5440ef0c22a3693066f5))
* **studio:** Studio writers may supply every field on create ([a89a9d4](https://github.com/supatype/server/commit/a89a9d4d76a17ea52129850cfa6d67662e10aa60))
* user filters and sessions, per-function logs, folder listing ([6988a5c](https://github.com/supatype/server/commit/6988a5c1d1c0309900d8f6a2e4546a124ffa8f96))


### Bug Fixes

* **admin:** report the database's host-side connection details for Studio ([44a9263](https://github.com/supatype/server/commit/44a92631ba28ffeb7818229d0fa8e9f9b6dd1f82))
* **auth:** explain a user delete refused by an onDelete restrict link ([13b8cd0](https://github.com/supatype/server/commit/13b8cd0bf442a45e5d7cf86e4b0ac5e36e9629fb))
* **auth:** include identities in the admin users list ([951fb3e](https://github.com/supatype/server/commit/951fb3ebcaceb15be6509053d0bd9cbff76bcecb))
* **auth:** keep email templates saved from Studio in the database ([c189419](https://github.com/supatype/server/commit/c18941929419f386d62151012e20fa0fc2ad4706))
* **auth:** put custom OAuth provider callbacks under /auth/v1 ([19774c6](https://github.com/supatype/server/commit/19774c663936a985382750294b3575c92cd02aca))
* **auth:** read a user's identities oldest first, so the primary provider is stable ([9b25902](https://github.com/supatype/server/commit/9b25902d0f015dc688cc23f8bc93eaed16cb223f))
* **auth:** remove a deleted user's Studio membership, keep the last admin, lock the guard and audit the caller ([80129dd](https://github.com/supatype/server/commit/80129ddee88bf7712dd2de0d27d92bdf4457b3c1))
* **auth:** request the openid scope from Keycloak ([fc35b0f](https://github.com/supatype/server/commit/fc35b0f6c73d63e6646916c4b99770926631d415))
* **ci:** name the cloud and server repositories as they are now called ([246ee09](https://github.com/supatype/server/commit/246ee09be230e067a328affb2b4dc031e068ee35))
* **config:** let the container environment win over the project .env again ([cd57bfa](https://github.com/supatype/server/commit/cd57bfa8145b6ed7ec95320a125838fbbdab671a))
* **deps:** bump Go to 1.26.10 for a reachable crypto/x509 vulnerability ([c7ede13](https://github.com/supatype/server/commit/c7ede13cfa7254791efa35bf4f6dfd8f95628dd2))
* **deps:** bump Go to 1.26.9 and x/net, x/text, otel for reachable vulns ([167d0df](https://github.com/supatype/server/commit/167d0df14d7aab82ed96580c104137a4f812dece))
* **functions:** require the service-role key in dev mode too (SC1) ([b4b6e98](https://github.com/supatype/server/commit/b4b6e985c8e6fad1d4d532daae486cfacb864b77))
* **gateway:** always allow the site URL, whatever list is saved ([5109bff](https://github.com/supatype/server/commit/5109bffff9afc0b2c9828bb25fc71301daf25b93))
* **gateway:** answer /graphql/v1 with 501 graphql_unavailable where Postgres has no pg_graphql ([32f0928](https://github.com/supatype/server/commit/32f0928eeb63e252fece4c0f835983f4f863d4d9))
* **gateway:** decide CORS at the gateway, defaulting to the site URL ([b73c96e](https://github.com/supatype/server/commit/b73c96e432ef302036dad97b8a37ef9468504919))
* **gateway:** name create_records too in the drafts insert hint ([3ab9ee5](https://github.com/supatype/server/commit/3ab9ee5e9616e51702afe951dd87c2a0b8bca62d))
* **gateway:** run GraphQL as the caller, not as the service role ([2e3b0be](https://github.com/supatype/server/commit/2e3b0bee9d56d9f9ba4c8afe59076bb87aef31dc))
* **health:** report GraphQL as disabled when SUPATYPE_GRAPHQL_DISABLED is set ([9ccf9f4](https://github.com/supatype/server/commit/9ccf9f4e170fe25b474c2b97f414e07d3b7718b1))
* **keyspace:** refuse an expiry a set cannot carry before writing it ([fc4806f](https://github.com/supatype/server/commit/fc4806f248ffa7494dd2cd0832ddb2ce603cd60c))
* **metadata:** match policies and rls_status on the exact schema name ([8faa048](https://github.com/supatype/server/commit/8faa0486a9bc8479371796e1f3072a7e6d698387))
* **objstore:** answer list and remove in the storage service's shape ([5d85cb7](https://github.com/supatype/server/commit/5d85cb721059a50df43b89d4887181b8529f4a1e))
* **platformproxy:** present the control plane secret on every forwarded request ([8d29334](https://github.com/supatype/server/commit/8d293345075cad1b74deb65389b9fb8e01398d03))
* **proxy:** apply a manifest write that lands between the startup load and Watch ([dd99226](https://github.com/supatype/server/commit/dd99226c27ec5f5efb6cc4ed6d67a6cb759d5d23))
* **proxy:** forward each hop once by moving from Director to Rewrite ([a8b5ea4](https://github.com/supatype/server/commit/a8b5ea4ca673e41d474945cc6d1de0b3e3c59542))
* **proxy:** never drop a manifest push that lands during a reload ([0efcbb6](https://github.com/supatype/server/commit/0efcbb6878ffdabf5f869f075adfb173a8bed5c2))
* **proxy:** notice a manifest change the OS never reported ([87a0939](https://github.com/supatype/server/commit/87a0939d39d504599e0aa945904488bdc24e0eb0))
* **reloader:** report a watcher's own error, not the cancellation it causes ([a459d12](https://github.com/supatype/server/commit/a459d12559b55425fbeb3170788badbc906497c6))
* **storage:** serve every object sandboxed with a type it could parse ([9e295df](https://github.com/supatype/server/commit/9e295df0800d29d653d152b4b7c5288481a62024))
* **studio-members:** a failed membership change is a 503, not the caller's fault ([1867d3b](https://github.com/supatype/server/commit/1867d3b8781cd8ef9de274e78661cedf65fd604f))
* **studio-members:** trust the seed's source mark only on rows the seed wrote ([c7d0fd3](https://github.com/supatype/server/commit/c7d0fd32da2f999123b4c77829779c4fa92bf608))
* **studio:** acting as yourself keeps administration and the session ([62d8ff5](https://github.com/supatype/server/commit/62d8ff544dfeca870987d935be50615e781682b7))
* **studio:** answer a field's create verdict per row, as the database judges it ([f818473](https://github.com/supatype/server/commit/f818473d5f2aa679d74667d2cb7feffab769708f))
* **studio:** audit chunked bodies, the routed path and SQL editor statements ([7cde47a](https://github.com/supatype/server/commit/7cde47a94e6502f42083c787cde48cd33e1ab7b1))
* **studioauth:** proxy refusals carry the status code in error and the sentence in message ([6bb5dd3](https://github.com/supatype/server/commit/6bb5dd37ae6a9544078250c381b6457b9b8695e2))
* **studioauth:** refuse disabling, deleting or re-roling your own account ([15af697](https://github.com/supatype/server/commit/15af697d9b2d130c106b5bebd9b9ce466ed99b01))
* **studioauth:** refuse disabling, deleting or re-roling your own account ([ea8f04f](https://github.com/supatype/server/commit/ea8f04fd63209e7303198fcdcf34d2c1c602c7a5))
* **studiobootstrap:** compare numeric claims as Postgres prints them ([080ac60](https://github.com/supatype/server/commit/080ac60afd742b5223b5afda5d4593f14b16c1dd))
* **studio:** give every Studio API error a code that matches its status ([b6b103b](https://github.com/supatype/server/commit/b6b103bda0b17bc8991f14b2e62a0da617580059))
* **studio:** judge GraphQL requests by their operations, not their method ([6d54902](https://github.com/supatype/server/commit/6d54902e8f30be08426d072e94295371d7b93ccd))
* **studio:** read the schema state as text, and say when field access is unavailable ([04366c5](https://github.com/supatype/server/commit/04366c596057ba7234665e985593f690af45a500))
* **studio:** refuse non-admin Studio roles acting on a Studio admin's account ([1d58753](https://github.com/supatype/server/commit/1d58753fb95313fa8c0eb6930ec40a08f1403439))
* **studio:** remove the STUDIO_OPEN_DEV bypass ([97daed8](https://github.com/supatype/server/commit/97daed881308efe0ba158f901bad2841758fbd10))
* **studio:** require admin for every non-content route through the Studio proxy ([1614dbe](https://github.com/supatype/server/commit/1614dbe9f32cd1ab79462c16891d666c78a84831))
* **studio:** send Studio's Anonymous choice as a real anon client ([cfe307e](https://github.com/supatype/server/commit/cfe307e635a090f5eb33b2fc3d5c7a8dad4070ed))
* **studio:** sign URLs only from exact body keys, and cap Studio signing in the store ([002a45c](https://github.com/supatype/server/commit/002a45ce356dc771270ac916f5273ba0b981c6f9))
* **test:** re-exec the dotenv precedence test from os.Executable, not argv[0] ([ef0c576](https://github.com/supatype/server/commit/ef0c57673850495d6dd0728d51b14498e6e5ccdc))

## [2.1.1](https://github.com/supatype/server/compare/v2.1.0...v2.1.1) (2026-09-23)


### Bug Fixes

* **admin:** scan registrations_loaded as the boolean it is ([83b2e03](https://github.com/supatype/server/commit/83b2e039dbff24a725b7a50a5aa2b422d0681d08))
* **admin:** scan registrations_loaded as the boolean it is ([5b701e6](https://github.com/supatype/server/commit/5b701e65140b47d4ded5486393244a7227fe508e))

## [2.1.0](https://github.com/supatype/server/compare/v2.0.1...v2.1.0) (2026-09-23)


### Features

* **admin:** serve the keyspace and row-cache views to Studio ([8dfdafc](https://github.com/supatype/server/commit/8dfdafc434599bbb6b170d35ffc838477e3f4b9b))
* **cacheceiling:** the schema is a ceiling the runtime may only narrow ([8e41044](https://github.com/supatype/server/commit/8e410440ce71abae4ea6038a39879b3c04853c6d))
* **cache:** enforce the schema's ceiling on the read path, and show it ([691ab57](https://github.com/supatype/server/commit/691ab5742329e43125a09af2403e3a52e71eb4f2))
* **cache:** enforce the schema's ceiling on the read path, and show it ([94b84f1](https://github.com/supatype/server/commit/94b84f17dbc1f30db8fb2ec61c6a35b8e4e6456a))
* **functions:** relay the worker's log stream, and read its structured lines ([8a64034](https://github.com/supatype/server/commit/8a64034a26cfad3be0792ec25d1528e1763a8abe))
* **keyspace:** hold two keyspaces, and read each thing from the right one ([cebc456](https://github.com/supatype/server/commit/cebc456160d9eb467fc83c2ddcc138d8231a6499))
* **keyspace:** rename the cache client to keyspace and add SUPATYPE_KEYSPACE_ADDR ([58a24a8](https://github.com/supatype/server/commit/58a24a833bcd767b8754a900730da83fc160138f))
* **keyspace:** rename the cache client to keyspace, add SUPATYPE_KEYSPACE_ADDR ([1ce75fd](https://github.com/supatype/server/commit/1ce75fd333ff2e8c477fb8afe72fb383d7c21bf6))
* **proxy:** carry the schema's cache ceiling on the route manifest ([7d971d8](https://github.com/supatype/server/commit/7d971d8f10709265e59fdf956e039e0549e4037f))
* **restcache:** count cache outcomes per table and serve them on the admin API ([2159e1a](https://github.com/supatype/server/commit/2159e1ad5a6513bd7d3a5b25e78803d8ae407411))
* **restcache:** file the response cache under cache:rest:{ref}:{hash} ([5d957d3](https://github.com/supatype/server/commit/5d957d35000e477da02b5eb07f216973d4dfd38e))
* **rowcache:** register tables for the row cache from the REST allowlist ([c9031d6](https://github.com/supatype/server/commit/c9031d6908456b025db2d75a125eee59741edd23))
* **studioauth:** signed, expiring preview links ([17a8b39](https://github.com/supatype/server/commit/17a8b396915747b4d86ec083373906964d611414))
* **studioauth:** tell Studio whether this caller sees drafts ([48c3aba](https://github.com/supatype/server/commit/48c3aba88adc0c3a0f3f4ff93d1e7711ea167453))
* **studio:** preview links that can be revoked one at a time ([79df06f](https://github.com/supatype/server/commit/79df06fd396b9f3cd44fbb76d17b96ca402caa44))


### Bug Fixes

* **apiconfig:** keep a managed pod's API config somewhere that survives a restart ([1e981b6](https://github.com/supatype/server/commit/1e981b60384a30ae94d38913b8cbc8a3b48219ce))
* **ci:** pin govulncheck, and take the grpc fix it found ([6e17660](https://github.com/supatype/server/commit/6e17660b71928970d10ac5c4e2b560049f15f639))
* **ci:** pin govulncheck, which [@latest](https://github.com/latest) stopped building ([30e5c0a](https://github.com/supatype/server/commit/30e5c0a9b186895b40eff82e67a35b16595c9400))
* **ci:** pin govulncheck, which [@latest](https://github.com/latest) stopped building ([951812b](https://github.com/supatype/server/commit/951812bacaa1ad72167173957725a25bc1a95a4a))
* **coverage:** keep the studioauth note in the one comment key the gate allows ([0c1935c](https://github.com/supatype/server/commit/0c1935c42c81c842eb6bfa60248189ba92d5b996))
* **deps:** take the grpc fix for GO-2026-6348 ([1e92f89](https://github.com/supatype/server/commit/1e92f89aaaa2d5e9e548cd2786dd1887605e24c2))
* **deps:** take the grpc fix for GO-2026-6348 ([d09c21e](https://github.com/supatype/server/commit/d09c21e1ec85577737eaf12acb3fc1e835b0536d))
* **functions:** list only what the worker will actually serve ([411d9d5](https://github.com/supatype/server/commit/411d9d5c39f79c2d7a14072e41754c8ecfb456e5))
* **proxy:** merge an overlay's validators, which were being dropped entirely ([4b4a9a9](https://github.com/supatype/server/commit/4b4a9a9d874c1d8cbb484eeb048b135882ae2dac))

## [2.0.1](https://github.com/supatype/server/compare/v2.0.0...v2.0.1) (2026-09-03)


### Bug Fixes

* **migrate:** wait for a database that is still starting instead of exiting ([5bbbb2f](https://github.com/supatype/server/commit/5bbbb2f36dfb9c69f433591e4fe1808500566dbf))
* **migrate:** wait for a database that is still starting instead of exiting ([e596f0e](https://github.com/supatype/server/commit/e596f0ea2e51e1d5aa376bb7c671a79212d8597b))

## [2.0.0](https://github.com/supatype/server/compare/v1.5.0...v2.0.0) (2026-09-01)


### ⚠ BREAKING CHANGES

* ten wire names change. The seven sb-auth-* response headers set on every token issue and refresh become st-auth-*, x-sb-error-code on every error response becomes x-st-error-code, the sb-forwarded-for request header becomes st-forwarded-for, and X-Supabase-Api-Version becomes X-Supatype-Api-Version. A client that sent the old version header to select the 2024-01-01 error shape will now get the initial shape instead.
* every GOTRUE_ variable is now SUPATYPE_, 573 of them. A deployment that still sets only the old names has no configuration at all, and the server refuses to start rather than running on defaults: it lists each stale variable with the name to use instead. Two variables are gone rather than renamed, because nothing ever read them under the names deployments were setting: SUPATYPE_API_API_EXTERNAL_URL is SUPATYPE_API_EXTERNAL_URL, and SUPATYPE_DB_DB_NAMESPACE is SUPATYPE_DB_NAMESPACE.

### Features

* name every header and variable after this service, not its ancestor ([c0f9d97](https://github.com/supatype/server/commit/c0f9d97ff67e3f4d3da79d8711c4f8ed246865c8))
* one configuration prefix, and no GoTrue left in the service ([81331f6](https://github.com/supatype/server/commit/81331f6039a69815ad63ad2eff05565cc9bb9e84))


### Bug Fixes

* **auth:** stop warning that two supported settings are unsupported ([9632849](https://github.com/supatype/server/commit/96328492522047bd8b9f932648fa68b26005fbbe))
* **config:** actually run the preflight that refuses the old prefix ([de41515](https://github.com/supatype/server/commit/de4151539601384683546ddf8eb0accf8f380892))
* **functions:** write an env file through the directory it lives in ([0e481ad](https://github.com/supatype/server/commit/0e481ad4280eaf4b74538a794cb7ddf6ef5e981e))
* **gateway:** keep the old prefix out of everything but the test that needs it ([26f1dbf](https://github.com/supatype/server/commit/26f1dbf7a253b082e6c18c86ae0f47d53b5587a7))
* **gateway:** load the test environment rather than assume it is exported ([3103805](https://github.com/supatype/server/commit/3103805f2bf8cacc13f00a503599c9394d9ccdc4))
* **hibp:** vendor the pwned-password client, and fix two concurrency defects ([125bd46](https://github.com/supatype/server/commit/125bd46fcca51c65d36b6cca9ed0966d6fee1e08))
* **hooks:** one clock for a hook's time budget, and a timeout test that holds ([f80e9a0](https://github.com/supatype/server/commit/f80e9a0a16ea6c6cb9f8fb2d482cf279ae364945))
* stop ignoring internal/auth ([f2d2319](https://github.com/supatype/server/commit/f2d23198b0b60a567807d07da1757abee8860b18))
* stop the service naming its ancestor on the wire and in the database ([8c48b8b](https://github.com/supatype/server/commit/8c48b8b67e5d4c82180cc029b82e4603cfe6ab53))
* **storage:** actually contact the database when dialling it ([e75bdf5](https://github.com/supatype/server/commit/e75bdf5319c0a1a269a3b1ae4e69f1f33f6983fc))

## [1.5.0](https://github.com/supatype/server/compare/v1.4.0...v1.5.0) (2026-08-27)


### Features

* **modelhooks:** run per-field validators, and name the field they refuse ([c33c453](https://github.com/supatype/server/commit/c33c45310b084e04c2ed1cfaaba504a874ac127e))

## [1.4.0](https://github.com/supatype/server/compare/v1.3.0...v1.4.0) (2026-08-15)


### Features

* **fields:** per-column verdicts for Studio and a masked-field header for REST ([5cb2e24](https://github.com/supatype/server/commit/5cb2e24c1002b053d1bbfd418ac15572c26e652c))
* **server:** call a hook and classify its answer ([4fd7c72](https://github.com/supatype/server/commit/4fd7c7280d985640a6af27dc578ff20c30803247))
* **server:** carry the model hook map through tenant config ([037fa68](https://github.com/supatype/server/commit/037fa68e672642ec5c0f61c73598fd50532ab940))
* **server:** cloud gateway wrap — per-request activity, auth MAU, non-prod robots ([0b98fb5](https://github.com/supatype/server/commit/0b98fb5de0bd3f15ab27634fb1abf1c5aaf780f6))
* **server:** make a hook chain count itself, and stop saying service_role skips hooks ([656be4f](https://github.com/supatype/server/commit/656be4fe24f95fd22b2e97da1e9b435acc17564d))
* **server:** model hooks on the write path, Studio as the caller, API keys on the data plane ([c7cd013](https://github.com/supatype/server/commit/c7cd0138e95c0d0ca0d1f593367f527cf240e131))
* **server:** mount model hooks on the REST write path ([995fbd7](https://github.com/supatype/server/commit/995fbd709816f56b6987be24211375af78789a15))
* **server:** previous() — the rows a write is about to change ([170a7af](https://github.com/supatype/server/commit/170a7afc7cf9027e1b0e01544e0978c9a2e9978f))
* **server:** read the hook map, and decide which hooks a REST write implies ([5bc843c](https://github.com/supatype/server/commit/5bc843c84f4e78c2aac0aa04e1c2ce8742a8a550))
* **server:** refuse the hooks namespace on the public functions path ([c243c1e](https://github.com/supatype/server/commit/c243c1ea6f61e3a26f437034ba4f86d4540c5798))
* **server:** require a project API key on the data plane; restrict dev bypass ([e7d2e18](https://github.com/supatype/server/commit/e7d2e1888780d9fa2b22aef20a868eb5db88654d))
* **server:** run a table's hooks around its writes ([2e3d602](https://github.com/supatype/server/commit/2e3d602261098178c62dee78f5657d2c7b268756))
* **studio:** act as the caller, not the service role ([cd0d4a2](https://github.com/supatype/server/commit/cd0d4a2296954fe0eb8bf669d84e722ae29f6a19))
* **studio:** enforce the membership role, not just admission ([78eea33](https://github.com/supatype/server/commit/78eea3380e0ffe39a8f78ac3006083897d64d7bc))
* **studio:** resolve Studio capability from membership, not JWT claims ([03b575f](https://github.com/supatype/server/commit/03b575f40de96603d405a3be5a70ef0a14e1e9db))
* **studio:** resolve Studio capability from the database ([3b75cb0](https://github.com/supatype/server/commit/3b75cb0a577d987c0f98698e754c7fed51c371ca))
* **studio:** schema and session bootstrap endpoints ([b278108](https://github.com/supatype/server/commit/b27810801e0f91b36b50475d50a0cd5df4ac254f))
* **studio:** Studio membership assignment API ([efdc09e](https://github.com/supatype/server/commit/efdc09e91759c724eed2dc9c437be6f0b3418727))


### Bug Fixes

* **auth:** do not require a role named `postgres` to run auth migrations ([2bafa4e](https://github.com/supatype/server/commit/2bafa4e62a2f05d8b5a7d464fbd7f664f1bc0dae))
* **build:** the builder image needs the Go version go.mod now requires ([f724465](https://github.com/supatype/server/commit/f7244652e5551245d784e7d30bf380f91af80552))
* **build:** the builder image needs the Go version go.mod now requires ([a3ef385](https://github.com/supatype/server/commit/a3ef3851429a2669b63754f8f442e3537ad93086))
* **deps:** clear the seven advisories govulncheck fails the build on ([b055844](https://github.com/supatype/server/commit/b055844b207d2401848c44df0bd8ca4809c31b69))
* **restcache:** never share a cache entry across callers by config flag ([6e2907f](https://github.com/supatype/server/commit/6e2907f3dbbd98b96f36a28756187899532f0ecf))
* **server:** encode the previous() response instead of assembling it by hand ([bbcc89b](https://github.com/supatype/server/commit/bbcc89bb5ddfed2664772e9c38b9df66efb2c8d8))
* **server:** resolve a hook's worker from the caller's tenant, not the platform's file ([516ae54](https://github.com/supatype/server/commit/516ae544a2670cade876f9de03ef933eaeb33f95))
* **server:** wait for Postgres instead of refusing to start ([f08d09e](https://github.com/supatype/server/commit/f08d09eda448f7cdb07751d3ab41cef7bc7f3904))


### Performance Improvements

* **dbpool:** raise the shared pool to 10 connections ([9b5d731](https://github.com/supatype/server/commit/9b5d7318079dff0a51d4e89f0b04741b0363906d))

## [1.3.0](https://github.com/supatype/server/compare/v1.2.0...v1.3.0) (2026-07-20)


### Features

* **server:** proxy /realtime/v1 to external WAL realtime ([fce6405](https://github.com/supatype/server/commit/fce640537e01b3e9437c2b0099213e745e52b3b6))
* **server:** proxy /realtime/v1 to external WAL realtime service ([5923d84](https://github.com/supatype/server/commit/5923d841587f3bade07c16e3b5334392bc15913d))


### Bug Fixes

* **deps:** bump Go to 1.25.12 for stdlib vuln fixes ([b3b5660](https://github.com/supatype/server/commit/b3b5660255f88b4097a6bd23cc937406ff4bc74a))
* **proxy:** rewrite WebSocket upgrade path after StripPrefix ([07472e3](https://github.com/supatype/server/commit/07472e3efc31aace7af78616c0e9e61c174dbac9))
* **proxy:** rewrite WebSocket upgrade path after StripPrefix ([fd9e5ca](https://github.com/supatype/server/commit/fd9e5ca68069374b8adf384f964ff88758fd1a50))

## [1.2.0](https://github.com/supatype/server/compare/v1.1.1...v1.2.0) (2026-06-28)


### Features

* **server:** REST GET cache with Valkey, admin API, and table cache config ([3dd0cd9](https://github.com/supatype/server/commit/3dd0cd9e99278deea8c55b6eac8703a6e0d7c6a3))


### Bug Fixes

* **server:** handle db.Close() errors in server.New bootstrap (gosec G104) ([cc44778](https://github.com/supatype/server/commit/cc44778e3b6c1045ddc14c4a3ed67cefb414a25f))

## [1.1.0](https://github.com/supatype/server/compare/v1.0.6...v1.1.0) (2026-06-15)


### Features

* **server:** add studio auth proxy routing and studioauth package ([3d4890f](https://github.com/supatype/server/commit/3d4890f2250186688d0e890aef9f5ff6a07f265f))


### Bug Fixes

* **deps:** bump Go to 1.25.11 for stdlib vuln fixes ([1ba324b](https://github.com/supatype/server/commit/1ba324b96d5de4092d902f013e899d0adb79f265))
* **mux:** proxy GraphQL to PostgREST graphql_public RPC ([60dfa4f](https://github.com/supatype/server/commit/60dfa4ff71f25bc17aa28a3a3e2f056b66392f6b))
* **release:** skip existing RC tags and make upload idempotent ([288f292](https://github.com/supatype/server/commit/288f29279f98e91fd22c201ce7ae4744526a11bd))
* **studioauth:** read admin config via OpenRoot to satisfy gosec G304 ([fc24acc](https://github.com/supatype/server/commit/fc24accf1e236df4bb9dd565b126dc29ccee98b6))
* **studioauth:** use restrictive file modes in roles tests for gosec ([56c3afb](https://github.com/supatype/server/commit/56c3afb4830e3448807232e178b1a2d64271d0d1))

## [1.0.6](https://github.com/supatype/server/compare/v1.0.5...v1.0.6) (2026-06-01)


### Bug Fixes

* **deps:** resolve govulncheck failures ([b510d93](https://github.com/supatype/server/commit/b510d93ad7d0e692391afbccfd9599599f0fb7b4))
* **deps:** resolve govulncheck failures ([d09b6b4](https://github.com/supatype/server/commit/d09b6b490643f5802a013e4779a5cee1c40d0932))
* **deps:** resolve second round of govulncheck failures ([9361833](https://github.com/supatype/server/commit/93618330ba0e728a34e63d5c92b9196471382d08))
* **docker:** bump build image to golang:1.25.10-alpine3.23 ([870211d](https://github.com/supatype/server/commit/870211db3b8c3c6f0e30306d99326c02ace4fba3))
* **test:** repair pre-existing make test failures ([90f5d10](https://github.com/supatype/server/commit/90f5d104633286cfaa8a6bb217537d940cec03d0))

## 1.0.0 (2026-03-13)

The first Supatype release, and the point from which this changelog is this
project's own.

`supatype-server` began as a fork of [supabase/auth](https://github.com/supabase/auth)
(formerly GoTrue) at **v2.187.0**, released 2026-02-24 and carried here as
commit `bdb13e34`. Everything before that tag belongs to that project. Its
changelog is [in its own repository](https://github.com/supabase/auth/blob/master/CHANGELOG.md),
and the entries it lists resolve against its commits, not this repository's.
They used to be reproduced below with their links rewritten to point here,
where they resolve to nothing.

What the fork is now is not what it was. The auth endpoints remain, but the
binary is one coherent service rather than an auth server with things wrapped
around it: a gateway in front of PostgREST, storage, functions, realtime,
Studio and the SQL runner; model hooks and field-level access control on the
write path; one configuration surface under the `SUPATYPE_` prefix, with no
`GOTRUE_` variable read anywhere; one owner for every database and cache
connection. The upstream history describes a different program.

The MIT licence and its attribution stay exactly as they are. See `LICENSE`.
