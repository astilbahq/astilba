-- name: InsertJobRequest :exec
-- unscoped: a request names a job by its kind and subject, and a job may serve every workspace.
INSERT INTO job_requests(kind,subject) VALUES(@kind,@subject);

-- name: TakeJobRequests :exec
-- unscoped: a job starting takes the requests made for it so far, which the work it is about to do
-- answers.
DELETE FROM job_requests WHERE kind = @kind AND subject = @subject;

-- name: JobRequested :one
-- unscoped: whether a job was asked for since it took its requests.
SELECT EXISTS(SELECT 1 FROM job_requests WHERE kind = @kind AND subject = @subject)::bool;
