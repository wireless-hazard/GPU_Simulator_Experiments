-- Module 1, example 04: the launch path as recorded by MGPUSim's -trace-vis.
-- Tables (Akita trace schema): akita$trace(ID, ParentID, Kind, What, Location,
-- StartTime, EndTime) with times in picoseconds, and akita$location(ID, Locale).
-- Usage: sqlite3 -readonly -header -column timeline.sqlite3 < timeline.sql

-- 1. Every step of every kernel launch, in time order.
DROP VIEW IF EXISTS temp.steps;
CREATE TEMP VIEW steps AS
SELECT t.StartTime / 1000.0 AS start_ns,
       (t.EndTime - t.StartTime) / 1000.0 AS dur_ns,
       CASE
         WHEN l.Locale = 'Driver.GPU.outgoing'                           AND t.What = 'LaunchKernelReq' THEN '1 doorbell sent by driver'
         WHEN l.Locale = 'GPU[1].CommandProcessor.ToDriver.incoming'     AND t.What = 'LaunchKernelReq' THEN '2 doorbell at CP'
         WHEN l.Locale = 'GPU[1].CommandProcessor.ToQueue[0].outgoing'   AND t.What = 'ReadReq'         THEN '3 CP reads 64 B ring slot'
         WHEN l.Locale = 'GPU[1].CommandProcessor.ToQueue[0].incoming'   AND t.What = 'DataReadyRsp'    THEN '4 packet bytes arrive'
         WHEN l.Locale = 'GPU[1].CommandProcessor.req_in'                AND t.What = 'LaunchKernelReq' THEN '5 CP processes the dispatch'
         WHEN l.Locale LIKE 'GPU[1].CommandProcessor.XCDDispatch[%].outgoing' AND t.What = 'XCDLaunch'  THEN '6 CP -> XCD partition'
         WHEN l.Locale LIKE 'GPU[1].XCD[%].HWS.ToCUs.outgoing'           AND t.What = 'MapWGReq'        THEN '7 work-group -> CU'
         WHEN l.Locale = 'GPU[1].CommandProcessor.ToDriver.outgoing'     AND t.What = 'LaunchKernelRsp' THEN '8 CP signals completion'
         WHEN l.Locale = 'Driver.GPU.incoming'                           AND t.What = 'LaunchKernelRsp' THEN '9 driver sees completion'
       END AS step,
       l.Locale AS location
FROM "akita$trace" t JOIN "akita$location" l ON l.ID = t.Location;

SELECT printf('%12.3f', start_ns) AS start_ns, printf('%9.3f', dur_ns) AS dur_ns, step, location
FROM steps WHERE step IS NOT NULL ORDER BY start_ns, step;

-- 2. Per launch: pair the n-th occurrence of each step.
WITH numbered AS (
  SELECT step, start_ns,
         ROW_NUMBER() OVER (PARTITION BY step ORDER BY start_ns) AS launch
  FROM steps
  WHERE step IN ('1 doorbell sent by driver', '2 doorbell at CP', '3 CP reads 64 B ring slot',
                 '4 packet bytes arrive', '8 CP signals completion', '9 driver sees completion')
)
SELECT launch,
       printf('%.3f', MAX(CASE WHEN step LIKE '2%' THEN start_ns END) - MAX(CASE WHEN step LIKE '1%' THEN start_ns END)) AS doorbell_to_cp_ns,
       printf('%.3f', MAX(CASE WHEN step LIKE '3%' THEN start_ns END) - MAX(CASE WHEN step LIKE '2%' THEN start_ns END)) AS cp_to_fetch_ns,
       printf('%.3f', MAX(CASE WHEN step LIKE '4%' THEN start_ns END) - MAX(CASE WHEN step LIKE '3%' THEN start_ns END)) AS fetch_ns,
       printf('%.3f', MAX(CASE WHEN step LIKE '8%' THEN start_ns END) - MAX(CASE WHEN step LIKE '4%' THEN start_ns END)) AS dispatch_to_done_ns,
       printf('%.3f', MAX(CASE WHEN step LIKE '9%' THEN start_ns END) - MAX(CASE WHEN step LIKE '1%' THEN start_ns END)) AS doorbell_to_host_done_ns
FROM numbered GROUP BY launch ORDER BY launch;
